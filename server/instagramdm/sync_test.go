package instagramdm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

const syncEpoch = 1700000000

// 実際の再起動・複数インスタンスと同様に、世代番号付きのJSONだけを共有する。
type syncMemory struct {
	mu         sync.Mutex
	generation int64
	raw        []byte
	writes     [][]byte
	failAt     int64
	barrier    *sync.WaitGroup
}

func (m *syncMemory) Load(context.Context) ([]byte, int64, error) {
	m.mu.Lock()
	raw, gen := bytes.Clone(m.raw), m.generation
	m.mu.Unlock()
	if m.barrier != nil {
		m.barrier.Done()
		m.barrier.Wait()
	}
	return raw, gen, nil
}

func (m *syncMemory) Save(_ context.Context, b []byte, gen int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != m.generation || m.failAt == gen+1 {
		return 0, errors.New("generation mismatch")
	}
	m.generation++
	m.raw = bytes.Clone(b)
	m.writes = append(m.writes, m.raw)
	return m.generation, nil
}

type syncPost struct {
	root, text string
	outgoing   bool
}

type syncFixture struct {
	db                                   *syncMemory
	events                               []Message
	since, start                         int64
	histories                            [][]ContextLine
	posts                                []syncPost
	reminders, cutoffs                   []string
	stoppedAt                            string
	postErr, stopErr, readErr, verifyErr error
}

func (f *syncFixture) Verify(context.Context) error { return f.verifyErr }

func (f *syncFixture) Recent(_ context.Context, since int64) ([]Conversation, error) {
	f.since = since
	if len(f.events) == 0 {
		return nil, nil
	}
	return []Conversation{{ID: "sensitive-chat", PeerID: "sensitive-peer", OwnID: "sensitive-team", Username: "sensitive-handle", Updated: f.events[len(f.events)-1].At}}, nil
}

func (f *syncFixture) Messages(_ context.Context, _ Conversation, _, start int64) ([]Message, error) {
	f.start = start
	// 古いDMや重複も含めて返し、転送直前の再チェックを検証する。
	return f.events, f.readErr
}

func (f *syncFixture) Decide(_ context.Context, body string, history []ContextLine) (Verdict, error) {
	f.histories = append(f.histories, slices.Clone(history))
	switch body {
	case "営業":
		return Ignore, nil
	case "ありがとう":
		return Done, nil
	default:
		return Reply, nil
	}
}

func (f *syncFixture) Notify(_ context.Context, root, _, body string, _ time.Time, out bool) (string, error) {
	f.posts = append(f.posts, syncPost{root, body, out})
	return fmt.Sprintf("1700000001.%06d", len(f.posts)), f.postErr
}

func (f *syncFixture) Stopped(_ context.Context, _, after string) (bool, error) {
	f.cutoffs = append(f.cutoffs, after)
	return f.stoppedAt == after, f.stopErr
}

func (f *syncFixture) Remind(_ context.Context, root string) (string, error) {
	f.reminders = append(f.reminders, root)
	return "1700086401.000001", f.postErr
}

func (f *syncFixture) add(offset int64, body string, out bool) {
	f.events = append(f.events, Message{ID: fmt.Sprintf("sensitive-id-%d", len(f.events)), At: syncEpoch + offset, Text: body, Outgoing: out})
}

func (f *syncFixture) worker() *syncer {
	return &syncer{source: f, slack: f, ai: f, store: f.db, scope: fingerprint("sensitive-team", "sensitive-channel")}
}

func (f *syncFixture) probe() connectionCheck {
	return connectionCheck{f, f.Verify, f.db.Load, f.worker().scope}
}

func (f *syncFixture) tick(t *testing.T, offset int64, want error) {
	t.Helper()
	if err := f.worker().run(t.Context(), syncEpoch+offset); !errors.Is(err, want) {
		t.Fatalf("offset %d: got %v, want %v", offset, err, want)
	}
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := &syncFixture{db: &syncMemory{}}
	f.tick(t, 0, nil)
	return f
}

func TestSyncCheckAndFirstStart(t *testing.T) {
	f := &syncFixture{db: &syncMemory{}}
	f.add(-10, "古いDM", false)
	f.add(0, "起動と同じ秒", false)
	if err := f.probe().Check(t.Context(), syncEpoch-30); err != nil || f.db.generation != 0 || f.start != 0 || f.since != syncEpoch-29 {
		t.Fatal("check mode changed state or read bodies")
	}
	f.tick(t, 0, nil)
	if f.db.generation != 1 || f.start != 0 || f.since != syncEpoch+1 {
		t.Fatal("first run should only mark the start")
	}
	f.add(1, "新着", false)
	if err := f.probe().Check(t.Context(), syncEpoch+10); err != nil || f.db.generation != 1 || f.start != 0 || len(f.posts) != 0 {
		t.Fatal("check mode delivered a DM")
	}
	f.tick(t, 10, nil)
	if f.start != syncEpoch+1 || len(f.posts) != 1 || f.posts[0].text != "新着" || len(f.histories) != 1 || len(f.histories[0]) != 0 {
		t.Fatal("pre-activation DM exposed")
	}
	f.verifyErr = errors.New("disabled")
	f.tick(t, 86415, errVerify)
	if len(f.reminders) > 0 {
		t.Fatal("reminder sent to unverified channel")
	}
}

func TestSyncHistoryThreadAndManualReply(t *testing.T) {
	f := newSyncFixture(t)
	f.add(1, "sensitive-本文", false)
	f.tick(t, 2, nil)
	f.add(3, "公式1", true)
	f.add(4, "質問1", false)
	f.add(5, "質問2", false)
	f.add(6, "質問3", false)
	f.add(7, "質問4", false)
	f.tick(t, 8, nil)
	f.tick(t, 9, nil)
	f.add(10, "公式2", true)
	f.tick(t, 11, nil)
	f.tick(t, 86420, nil)
	if len(f.posts) != 7 || f.posts[0].root != "" || len(f.histories) != 5 || len(f.reminders) != 0 {
		t.Fatal("missing, duplicate, or unnecessary notice")
	}
	for i, p := range f.posts {
		if (i != 0 && p.root != "1700000001.000001") || p.outgoing != f.events[i].Outgoing || p.text != f.events[i].Text {
			t.Fatal("lost thread, direction, or body")
		}
	}
	if !slices.Equal(f.histories[4], []ContextLine{{true, "公式1"}, {false, "質問1"}, {false, "質問2"}, {false, "質問3"}}) {
		t.Fatal("incorrect four-message context")
	}
	for _, b := range f.db.writes {
		for _, part := range []string{"sensitive-", "公式", "質問"} {
			if bytes.Contains(b, []byte(part)) {
				t.Fatal("raw identifiers or DM body in persisted state")
			}
		}
	}
}

func TestSyncIgnoredConversation(t *testing.T) {
	f := newSyncFixture(t)
	f.add(1, "スカウト", true)
	f.add(2, "営業", false)
	f.add(3, "営業への返信", true)
	f.tick(t, 4, nil)
	if len(f.posts) != 0 {
		t.Fatal("unrelated exchange created a Slack thread")
	}
	f.add(5, "質問", false)
	f.add(6, "ありがとう", false)
	f.tick(t, 7, nil)
	f.add(8, "営業", false)
	f.tick(t, 9, nil)
	f.add(10, "営業への返信", true)
	f.tick(t, 11, nil)
	f.tick(t, 86415, nil)
	if len(f.posts) != 2 || f.posts[0].text != "質問" || f.posts[1].text != "ありがとう" || len(f.reminders) != 0 {
		t.Fatal("unrelated manual reply was forwarded or a closed thread got a reminder")
	}
	f.add(86416, "新しい質問", false)
	f.add(86417, "新しい返信", true)
	f.tick(t, 86418, nil)
	if len(f.posts) != 4 || !f.posts[3].outgoing || f.posts[3].root != "1700000001.000001" {
		t.Fatal("recruitment follow-up did not restore the thread")
	}
}

func TestSyncReminderAndStop(t *testing.T) {
	for _, stop := range []bool{true, false} {
		t.Run(fmt.Sprintf("stop=%v", stop), func(t *testing.T) {
			f := newSyncFixture(t)
			f.add(1, "質問", false)
			f.tick(t, 2, nil)
			f.add(60, "質問の補足", false)
			f.tick(t, 61, nil)
			f.tick(t, 86459, nil)
			if len(f.cutoffs) != 0 || len(f.reminders) != 0 {
				t.Fatal("reminder before 24h from latest DM")
			}
			if stop {
				f.stoppedAt = "1700000001.000002"
			}
			f.tick(t, 86460, nil)
			f.tick(t, 86461, nil)
			if !slices.Equal(f.cutoffs, []string{"1700000001.000002"}) {
				t.Fatal("stop checked against wrong response or repeated")
			}
			if stop {
				if len(f.reminders) != 0 {
					t.Fatal("stop ignored")
				}
				f.add(86462, "別の質問", false)
				f.tick(t, 86463, nil)
				f.tick(t, 86462+86400, nil)
				f.tick(t, 86462+86401, nil)
				if !slices.Equal(f.cutoffs, []string{"1700000001.000002", "1700000001.000003"}) {
					t.Fatal("new inbound did not reset stop")
				}
			}
			if !slices.Equal(f.reminders, []string{"1700000001.000001"}) {
				t.Fatal("expected one reminder in original thread")
			}
		})
	}
}

func TestSyncAmbiguousWrite(t *testing.T) {
	for _, stage := range []string{"post", "persist", "reminder"} {
		t.Run(stage, func(t *testing.T) {
			f := newSyncFixture(t)
			f.add(1, "質問", false)
			switch stage {
			case "post":
				f.postErr = ErrUncertain
				f.tick(t, 2, ErrUncertain)
			case "persist":
				f.db.failAt = 3 // 予約は保存成功、実際の送信後の書き込みだけが失敗
				f.tick(t, 2, errState)
				f.db.failAt = 0
			case "reminder":
				f.tick(t, 2, nil)
				f.postErr = ErrUncertain
				f.tick(t, 86401, ErrUncertain)
			}
			f.postErr = nil
			f.tick(t, 86402, ErrUncertain)
			f.tick(t, 86403, ErrUncertain)
			if len(f.posts) != 1 || len(f.reminders) > 1 || (stage == "reminder") != (len(f.reminders) == 1) {
				t.Fatal("ambiguous write was retried")
			}
		})
	}
}

func TestSyncRetryOnlyAfterExplicitFailure(t *testing.T) {
	f := newSyncFixture(t)
	f.add(1, "質問", false)
	f.postErr = errSlack
	f.tick(t, 2, errDelivery)
	f.postErr = nil
	f.tick(t, 3, nil)
	if len(f.posts) != 2 {
		t.Fatal("definitive failure never retried")
	}
	f.stopErr = errSlack
	f.tick(t, 86401, errStop)
	if len(f.reminders) != 0 {
		t.Fatal("stop check failed open")
	}
	f.stopErr = nil
	f.tick(t, 86402, nil)
	if len(f.reminders) != 1 {
		t.Fatal("stop check was not retried")
	}
}

func TestSyncConcurrentCAS(t *testing.T) {
	f := newSyncFixture(t)
	f.add(1, "質問", false)
	g := &syncFixture{db: f.db, events: slices.Clone(f.events)}
	f.db.barrier = &sync.WaitGroup{}
	f.db.barrier.Add(2)
	results := make(chan error, 2)
	for _, worker := range []*syncer{f.worker(), g.worker()} {
		go func() { results <- worker.run(t.Context(), syncEpoch+2) }()
	}
	e1, e2 := <-results, <-results
	if !((e1 == nil && e2 == errState) || (e2 == nil && e1 == errState)) || len(f.posts)+len(g.posts) != 1 {
		t.Fatal("concurrent runs did not claim exactly once")
	}
}

func TestSyncNoReminderOnReadFailure(t *testing.T) {
	f := newSyncFixture(t)
	f.add(1, "質問", false)
	f.tick(t, 2, nil)
	f.add(86400, "返信", true)
	f.readErr = errIGRead
	f.tick(t, 86401, errRead)
	if len(f.reminders) > 0 || len(f.posts) != 1 {
		t.Fatal("an incomplete read should never trigger a reminder")
	}
	f.readErr = nil
	f.tick(t, 86402, nil)
	if len(f.reminders) > 0 || len(f.posts) != 2 || !f.posts[1].outgoing {
		t.Fatal("missed manual reply on recovery")
	}
}

func TestSyncLateInboundCannotRearmClosedThread(t *testing.T) {
	f := newSyncFixture(t)
	f.add(10, "見学希望", false)
	f.add(20, "案内済み", true)
	f.tick(t, 21, nil)
	f.add(15, "遅れて届いた補足", false)
	f.events[1], f.events[2] = f.events[2], f.events[1]
	f.tick(t, 22, nil)
	f.tick(t, 86425, nil)
	if len(f.posts) != 3 || len(f.reminders) != 0 {
		t.Fatal("late delivery overwrote the latest reply status")
	}
}

func TestSyncFullWindowAndScope(t *testing.T) {
	f := newSyncFixture(t)
	for range 20 {
		f.add(1, "同じ秒の別メッセージ", false)
	}
	f.readErr = ErrWindowFull
	f.tick(t, 2, ErrWindowFull)
	f.tick(t, 3, ErrWindowFull)
	if len(f.posts) != 20 {
		t.Fatal("lost or duplicated messages at window limit")
	}
	bad := f.worker()
	bad.scope = fingerprint("wrong account")
	if err := bad.run(t.Context(), 120+syncEpoch); err != errState {
		t.Fatal("accepted another account's state")
	}
	f.db.raw = []byte("{")
	f.tick(t, 121, errState)
}
