package instagramdm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

type inboxView interface {
	Verify(context.Context) error
	Recent(context.Context, int64) ([]Conversation, error)
}
type inbox interface {
	inboxView
	Messages(context.Context, Conversation, int64, int64) ([]Message, error)
}
type destination interface {
	Verify(context.Context) error
	Notify(context.Context, string, string, string, time.Time, bool) (string, error)
	Stopped(context.Context, string, string) (bool, error)
	Remind(context.Context, string) (string, error)
}
type judge interface {
	Decide(context.Context, string, []ContextLine) (Verdict, error)
}
type stateStore interface {
	Load(context.Context) ([]byte, int64, error)
	Save(context.Context, []byte, int64) (int64, error)
}

// 本文・利用者名・Instagramの生IDを保持しない。Slackへの書き込み直前に
// Pending を確定し、結果不明のときはその会話の自動再送だけを止める。
type thread struct {
	Root, LastTS string
	LastAt, Due  int64
	Pending      string
	Unrelated    bool
}
type state struct {
	Scope         string
	Start, Cursor int64
	Seen          map[string]int64
	Threads       map[string]*thread
}

func fingerprint(fields ...string) string {
	h := sha256.New()
	for _, v := range fields {
		fmt.Fprintf(h, "%d:", len(v))
		h.Write([]byte(v))
	}
	return hex.EncodeToString(h.Sum(nil))
}

var (
	errState    = errors.New("notification state unavailable")
	errVerify   = errors.New("check account or channel")
	errRead     = errors.New("incomplete inbox")
	errDecision = errors.New("classification unavailable")
	errDelivery = errors.New("slack delivery failed")
	errStop     = errors.New("slack stop check unavailable")
)

type syncer struct {
	source inbox
	slack  destination
	ai     judge
	store  stateStore
	scope  string
	// 関数呼び出しごとに独立したスナップショットを使う。
	doc                    state
	generation             int64
	sent, windows, blocked int
}

func (s *syncer) save(ctx context.Context) error {
	data, err := json.Marshal(&s.doc)
	if err != nil {
		return errState
	}
	gen, err := s.store.Save(ctx, data, s.generation)
	if err != nil || gen <= 0 || gen == s.generation {
		return errState
	}
	s.generation = gen
	return nil
}

// 確認処理は会話一覧、宛先照合、状態の読み取りだけを受け取る。
type connectionCheck struct {
	source      inboxView
	verifySlack func(context.Context) error
	load        func(context.Context) ([]byte, int64, error)
	scope       string
}

func (c connectionCheck) Check(ctx context.Context, now int64) error {
	if _, _, err := c.open(ctx, now); err != nil {
		return err
	}
	return checkRecent(ctx, c.source, now)
}

func checkRecent(ctx context.Context, source inboxView, now int64) error {
	if _, err := source.Recent(ctx, now+1); err != nil {
		return errRead
	}
	return nil
}

func (c connectionCheck) open(ctx context.Context, now int64) (state, int64, error) {
	var d state
	if c.verifySlack(ctx) != nil {
		return state{}, 0, errVerify
	}
	if c.source.Verify(ctx) != nil {
		return state{}, 0, errIGScope
	}
	raw, gen, err := c.load(ctx)
	if err != nil || gen < 0 {
		return state{}, 0, errState
	}

	if gen == 0 && len(raw) == 0 {
		// 秒精度のAPIで、起動した秒に既にあったDMを誤って遡及配信しない。
		d = state{Scope: c.scope, Start: now + 1, Cursor: now + 1, Seen: map[string]int64{}, Threads: map[string]*thread{}}
		return d, gen, nil
	}
	if gen == 0 || json.Unmarshal(raw, &d) != nil || d.Scope != c.scope || d.Start <= 0 || d.Cursor < d.Start || d.Cursor > now+1 || d.Threads == nil || d.Seen == nil {
		return state{}, 0, errState
	}
	for _, t := range d.Threads {
		if t == nil || t.Due < 0 || (t.Root == "" && t.Due != 0) ||
			(t.Root != "" && (!slackTS.MatchString(t.Root) || !slackTS.MatchString(t.LastTS) || slackLater(t.Root, t.LastTS))) {
			return state{}, 0, errState
		}
	}
	return d, gen, nil
}

// 成功を確認できない状態で別のワーカーが投稿を重ねないよう、送信前後に
// GCSの世代番号を指定する。明示的に拒否された場合に限り後で再試行する。
func (s *syncer) deliver(ctx context.Context, t *thread, key string, send func() (string, error), apply func(string)) error {
	t.Pending = key
	if err := s.save(ctx); err != nil {
		return err
	}
	ts, err := send()
	if errors.Is(err, ErrUncertain) || err == nil && !slackTS.MatchString(ts) {
		return ErrUncertain
	}
	t.Pending = ""
	if err == nil {
		apply(ts)
		s.sent++
	}
	if e := s.save(ctx); e != nil {
		return e
	}
	if err != nil {
		return errDelivery
	}
	return nil
}

func (s *syncer) conversation(ctx context.Context, c Conversation, since int64) error {
	peer := fingerprint(c.PeerID)
	t := s.doc.Threads[peer]
	if t != nil && t.Pending != "" {
		return nil
	}
	messages, err := s.source.Messages(ctx, c, since, s.doc.Start)
	if errors.Is(err, ErrWindowFull) {
		s.windows++
	} else if err != nil {
		return errRead
	}
	history := make([]ContextLine, 0, 20)
	for _, m := range messages {
		if m.At < s.doc.Start {
			continue
		}
		previous := history
		history = append(history, ContextLine{Outgoing: m.Outgoing, Text: m.Text})
		if m.At < since {
			continue
		}
		id := fingerprint(c.PeerID, m.ID)
		if _, ok := s.doc.Seen[id]; ok {
			continue
		}
		label := Done
		if m.Outgoing {
			// 公式側から先に送ったスカウトや、営業DMへの返信だけで親を作らない。
			if t == nil || t.Root == "" || t.Unrelated {
				s.doc.Seen[id] = m.At
				continue
			}
		} else {
			label, err = s.ai.Decide(ctx, m.Text, previous[max(0, len(previous)-4):])
			if err != nil || (label != Ignore && label != Reply && label != Done) {
				return errDecision
			}
			if label == Ignore {
				if t != nil && m.At >= t.LastAt {
					t.Unrelated = true
				}
				s.doc.Seen[id] = m.At
				continue
			}
		}
		if t == nil {
			t = &thread{}
			s.doc.Threads[peer] = t
		}
		err = s.deliver(ctx, t, id, func() (string, error) {
			return s.slack.Notify(ctx, t.Root, c.Username, m.Text, time.Unix(m.At, 0), m.Outgoing)
		}, func(ts string) {
			s.doc.Seen[id] = m.At
			if t.Root == "" {
				t.Root = ts
			}
			// 遅れて届いた過去の報告は転送しても、新しい返信状態を巻き戻さない。
			if m.At >= t.LastAt {
				t.LastAt = m.At
				t.Unrelated = false
				t.LastTS = ts
				t.Due = 0
				if label == Reply {
					t.Due = m.At + 86400
				}
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *syncer) run(ctx context.Context, now int64) error {
	check := connectionCheck{s.source, s.slack.Verify, s.store.Load, s.scope}
	var err error
	s.doc, s.generation, err = check.open(ctx, now)
	if err != nil {
		return err
	}
	if s.generation == 0 {
		if err := checkRecent(ctx, s.source, now); err != nil {
			return err
		}
		return s.save(ctx)
	}
	since := max(s.doc.Start, s.doc.Cursor-180)
	list, err := s.source.Recent(ctx, since)
	if err != nil {
		return errRead
	}
	// バッチが時間切れになっても古い会話から進む。再実行時は既送信分を飛ばす。
	sort.SliceStable(list, func(i, j int) bool { return list[i].Updated < list[j].Updated })
	var problem error
	for _, c := range list {
		if c.Updated < since {
			continue
		}
		if e := s.conversation(ctx, c, since); e != nil {
			if errors.Is(e, errState) || ctx.Err() != nil {
				return errState
			}
			problem = e
		}
	}
	if problem != nil {
		return problem
	} // 取得が不完全なときは催促を送らない。
	for _, t := range s.doc.Threads {
		if t.Pending != "" {
			s.blocked++
			continue
		}
		if t.Due == 0 || now < t.Due {
			continue
		}
		stop, e := s.slack.Stopped(ctx, t.Root, t.LastTS)
		if e != nil {
			problem = errStop
			continue
		}
		if stop {
			t.Due = 0
			continue
		}
		e = s.deliver(ctx, t, "remind-"+t.LastTS, func() (string, error) {
			return s.slack.Remind(ctx, t.Root)
		}, func(string) { t.Due = 0 })
		if e != nil {
			return e
		}
	}
	s.doc.Cursor = max(now, s.doc.Cursor)
	for id, at := range s.doc.Seen {
		if at < s.doc.Cursor-180 {
			delete(s.doc.Seen, id)
		}
	}
	if e := s.save(ctx); e != nil {
		return e
	}
	if s.blocked > 0 {
		return ErrUncertain
	}
	if s.windows > 0 {
		return ErrWindowFull
	}
	return problem
}
