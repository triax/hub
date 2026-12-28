package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/triax/hub/server/recruit"
)

// The in-memory collaborators keep the API boundary observable without
// contacting Slack, Sheets, or a model.
type prodProcessFixture struct {
	run                                    prodRun
	state                                  prodState
	now                                    time.Time
	source                                 prodJob
	reports                                []recruit.Report
	results                                []recruit.RecordResult
	parents                                []string
	samples                                [][]recruit.Report
	sources                                []recruit.Source
	asks                                   []recruit.Review
	closes, choices                        []string
	joined                                 []recruit.Profile
	digests                                []recruit.Daily
	links, commits                         int
	saved                                  []byte
	askErr, summaryErr, joinErr, selectErr error
}

func newProdProcess() *prodProcessFixture {
	f := &prodProcessFixture{
		now:     time.Date(2027, 1, 2, 9, 0, 0, 0, prodJST),
		source:  prodJob{Channel: "C01", Team: "T01", User: "U01", Text: "架空さんが練習に参加します。", TS: "1798848000.001000"},
		reports: []recruit.Report{{Name: "架空", Quote: "架空さんが練習に参加します。", Kind: "練習参加予定"}},
		results: []recruit.RecordResult{{ActivityID: "test-a", Profile: recruit.Profile{ID: "ST-A", Name: "架空 一郎", Team: "空色クラブ", University: "青空大学"}}},
	}
	f.state.prepare(f.now)
	f.run = prodRun{team: "T01", channel: "C01", chat: f, book: f, extract: func(_ context.Context, text, parent string) ([]recruit.Report, error) {
		f.parents = append(f.parents, parent)
		return append([]recruit.Report(nil), f.reports...), nil
	}}
	return f
}
func (f *prodProcessFixture) ambiguous() {
	f.results = []recruit.RecordResult{{ActivityID: "test-a", Candidates: []recruit.Profile{
		{ID: "ST-A", Name: "架空 一郎", University: "青空大学", Notes: "not shared", Contact: "LINE", Owner: "担当者"},
		{ID: "ST-B", Name: "架空 二郎", University: "白波大学", Notes: "not shared", Progress: "返信待ち"},
	}}}
}
func (f *prodProcessFixture) SaveBatch(_ context.Context, s recruit.Source, a []recruit.Report) ([]recruit.RecordResult, error) {
	f.samples = append(f.samples, a)
	f.sources = append(f.sources, s)
	return f.results, nil
}
func (f *prodProcessFixture) Save(_ context.Context, s recruit.Source, a recruit.Report, id string) (recruit.RecordResult, error) {
	f.choices = append(f.choices, id)
	if f.selectErr != nil {
		return recruit.RecordResult{}, f.selectErr
	}
	for _, r := range f.results {
		for _, p := range r.Candidates {
			if p.ID == id {
				return recruit.RecordResult{Profile: p, ActivityID: r.ActivityID}, nil
			}
		}
	}
	return recruit.RecordResult{}, recruit.ErrConflict
}
func (f *prodProcessFixture) ApproveJoin(_ context.Context, p recruit.Profile) error {
	f.joined = append(f.joined, p)
	return f.joinErr
}
func (f *prodProcessFixture) Allowed(_ context.Context, user string) (bool, error) {
	return user == "U01" || user == "U02", nil
}
func (f *prodProcessFixture) Permalink(_ context.Context, ts string) (string, error) {
	f.links++
	return "https://example.slack.com/archives/C01/p" + strings.ReplaceAll(ts, ".", ""), nil
}
func (f *prodProcessFixture) Ask(_ context.Context, q recruit.Review) (string, error) {
	if f.askErr != nil {
		return "", f.askErr
	}
	f.asks = append(f.asks, q)
	return fmt.Sprintf("1798848001.%06d", len(f.asks)), nil
}
func (f *prodProcessFixture) Close(_ context.Context, ts, msg string) error {
	f.closes = append(f.closes, ts)
	return nil
}
func (f *prodProcessFixture) Summary(_ context.Context, d recruit.Daily) error {
	if f.summaryErr != nil {
		return f.summaryErr
	}
	f.digests = append(f.digests, d)
	return nil
}
func (f *prodProcessFixture) save() error {
	bytes, err := json.Marshal(f.state)
	if err != nil {
		return err
	}
	f.commits++
	f.saved = bytes
	return nil
}
func (f *prodProcessFixture) restart(t *testing.T) {
	t.Helper()
	// Restore only the last durable checkpoint, not in-memory changes after it.
	f.state = prodState{}
	if err := json.Unmarshal(f.saved, &f.state); err != nil {
		t.Fatal(err)
	}
	f.state.prepare(f.now)
}
func (f *prodProcessFixture) send(t *testing.T, j prodJob) {
	t.Helper()
	if err := f.run.process(t.Context(), &f.state, j, f.now, f.save); err != nil {
		t.Fatal(err)
	}
}
func (f *prodProcessFixture) decision(t *testing.T, choice string) prodJob {
	t.Helper()
	if len(f.state.Pending) != 1 {
		t.Fatalf("want 1 review, got %d", len(f.state.Pending))
	}
	for id, p := range f.state.Pending {
		return prodJob{Team: f.run.team, Channel: f.run.channel, User: "U02", ReviewID: id, MessageTS: p.Q.MessageTS, Choice: choice}
	}
	panic("unreachable")
}

func TestProdProcessSilenceAndReplay(t *testing.T) {
	f := newProdProcess()
	f.reports = nil
	f.source.Text = "あとで集合です"
	f.send(t, f.source)
	if f.links != 0 || len(f.samples)+len(f.asks)+len(f.state.Counts)+len(f.state.Pending)+len(f.state.Threads) != 0 {
		t.Fatal("chatter caused a ledger or Slack action")
	}
	f = newProdProcess()
	f.reports[0].Inviter = "投稿者"
	f.results[0].Added = true
	f.send(t, f.source)
	f.send(t, f.source)
	if len(f.samples) != 1 || len(f.parents) != 1 || len(f.state.Counts) != 1 || len(f.asks)+len(f.joined) != 0 || f.samples[0][0].Inviter != f.source.User {
		t.Fatal("unexpected message or duplicate")
	}
	if !f.state.Counts["test-a"].New || !f.state.Counts["test-a"].Practice || f.state.Threads[f.source.TS].Name != "架空 一郎" {
		t.Fatal("missing person or activity")
	}
	f = newProdProcess()
	f.ambiguous()
	f.reports = []recruit.Report{{Name: "架空", Kind: "名刺配布済み", Number: "21"}, {Name: "架空", Kind: "名刺配布済み", Number: "34"}}
	f.results = append(f.results, recruit.RecordResult{ActivityID: "test-b", Candidates: f.results[0].Candidates})
	f.send(t, f.source)
	if !f.samples[0][0].Batch || !f.samples[0][1].Batch || len(f.state.Counts) != 2 || len(f.asks)+len(f.state.Pending) != 0 || f.state.Threads[f.source.TS].Name != "" {
		t.Fatal("a batch of surnames must not pick or ask for an individual")
	}
}

func TestProdProcessIdentityAndGuard(t *testing.T) {
	f := newProdProcess()
	f.ambiguous()
	f.send(t, f.source)
	valid := f.decision(t, "ST-B")
	if len(f.asks) != 1 || len(f.asks[0].Candidates) != 2 || valid.MessageTS == "" {
		t.Fatal("missing identity question")
	}
	for _, p := range f.asks[0].Candidates {
		if p.Notes != "" || p.Progress != "" || p.Owner != "" || p.Contact != "" {
			t.Fatal("nonessential ledger details leaked into question")
		}
	}
	for _, change := range []func(*prodJob){
		func(j *prodJob) { j.Channel = "C02" }, func(j *prodJob) { j.Team = "T02" }, func(j *prodJob) { j.User = "U99" },
		func(j *prodJob) { j.MessageTS = "1798848003.000001" }, func(j *prodJob) { j.Choice = "ST-X" }, func(j *prodJob) { j.Choice = "approve" },
	} {
		bad := valid
		change(&bad)
		if err := f.run.process(t.Context(), &f.state, bad, f.now, f.save); !errors.Is(err, recruit.ErrDenied) {
			t.Fatalf("unexpected authorization result %+v: %v", bad, err)
		}
	}
	if len(f.closes)+len(f.choices) != 0 || len(f.state.Pending) != 1 {
		t.Fatal("denied action changed state")
	}
	f.send(t, valid)
	f.send(t, valid)
	if len(f.state.Pending) != 0 || len(f.choices) != 1 || f.choices[0] != "ST-B" || len(f.closes) != 1 || f.closes[0] != valid.MessageTS || f.state.Threads[f.source.TS].Name != "架空 二郎" || f.state.Counts["test-a"].Person != prodKey("ST-B") {
		t.Fatal("selection did not resolve exactly once")
	}
	f = newProdProcess()
	f.ambiguous()
	f.send(t, f.source)
	skip := f.decision(t, "skip")
	f.send(t, skip)
	skip.Choice = "ST-B"
	f.send(t, skip)
	if len(f.closes) != 1 || len(f.choices)+len(f.state.Pending)+len(f.joined) != 0 || len(f.state.Counts) != 1 {
		t.Fatal("skipped identity was linked or original activity removed")
	}
}

func TestProdProcessThreadContextAndReply(t *testing.T) {
	f := newProdProcess()
	f.send(t, f.source)
	j := f.source
	j.TS = "1798848003.000001"
	j.Thread = f.source.TS
	j.Text = "来週練習に来てくれることになりました"
	f.reports = []recruit.Report{{Name: "架空一郎", Kind: "練習参加予定", Practice: "来週", Quote: j.Text}}
	f.results[0].ActivityID = "test-follow"
	f.send(t, j)
	if len(f.samples) != 2 || f.parents[1] != "架空 一郎" || f.sources[1].Parent != "架空 一郎" || f.samples[1][0].University != "青空大学" || f.samples[1][0].Team != "空色クラブ" || f.sources[1].ThreadTS != f.source.TS || !strings.Contains(f.sources[1].URL, "1798848003000001") {
		t.Fatal("reply attribution or source changed")
	}
	j.TS = "1798848002.000001"
	j.Text = "以前の報告"
	f.reports = nil
	f.send(t, j)
	if f.parents[2] != "" || f.state.Threads[f.source.TS].Latest != "1798848003.000001" {
		t.Fatal("out-of-order reply used later context")
	}

	f = newProdProcess()
	f.ambiguous()
	f.send(t, f.source)
	f.reports = nil
	j.TS = "1798848003.000002"
	j.Text = "了解です"
	f.send(t, j)
	if len(f.state.Pending) != 1 || len(f.choices) != 0 {
		t.Fatal("ack selected an identity")
	}
	j.TS = "1798848003.000003"
	j.Text = "白波大の方です！"
	j.User = "U99"
	if err := f.run.process(t.Context(), &f.state, j, f.now, f.save); !errors.Is(err, recruit.ErrDenied) {
		t.Fatalf("unauthorized reply %v", err)
	}
	j.User = "U02"
	f.send(t, j)
	f.send(t, j)
	if len(f.choices) != 1 || f.choices[0] != "ST-B" || len(f.state.Pending) != 0 || len(f.samples) != 1 {
		t.Fatal("thread resolution caused extra report or wrong selection")
	}
	q := f.asks[0]
	q.Candidates[1].University = q.Candidates[0].University
	if matchReply(q, "青空大学です") != "" {
		t.Fatal("shared school is ambiguous")
	}
}

func TestProdProcessJoinOnlyOnCertainty(t *testing.T) {
	for _, tc := range []struct {
		quote, kind, progress string
		want                  int
	}{
		{"架空一郎が正式に入部しました！", "入部の報告", "返信待ち", 1},
		{"架空一郎が入部しました。", "入部の報告", "入部済み", 0},
		{"架空一郎が入部したい", "入部の報告", "", 0},
		{"架空一郎が入部するかも", "入部の報告", "", 0},
		{"架空一郎が入部しました？", "入部の報告", "", 0},
		{"架空一郎が入部しました。", "入部検討", "", 0},
	} {
		f := newProdProcess()
		f.results[0].Profile.Progress = tc.progress
		f.source.Text = tc.quote
		f.reports = []recruit.Report{{Name: "架空一郎", Full: true, Quote: tc.quote, Kind: tc.kind}}
		f.send(t, f.source)
		f.send(t, f.source)
		if len(f.joined) != tc.want || len(f.asks) != 0 {
			t.Fatalf("unexpected join for %q", tc.quote)
		}
	}
	f := newProdProcess()
	f.ambiguous()
	f.reports[0].Kind = "入部の報告"
	f.reports[0].Quote = "架空さんが入部しました。"
	f.send(t, f.source)
	if len(f.joined) != 0 || len(f.asks) != 1 {
		t.Fatal("joined before resolving identity")
	}
	f.joinErr = recruit.ErrConflict
	f.send(t, f.decision(t, "ST-A"))
	if len(f.joined) != 1 || f.joined[0].ID != "ST-A" || len(f.state.Pending) != 0 {
		t.Fatal("manual conflict should not reapply the join")
	}
}

func TestProdProcessRecoverAfterCheckpoint(t *testing.T) {
	f := newProdProcess()
	f.ambiguous()
	f.askErr = errors.New("temporary failure")
	if e := f.run.process(t.Context(), &f.state, f.source, f.now, f.save); !errors.Is(e, f.askErr) {
		t.Fatal(e)
	}
	f.restart(t)
	if len(f.state.Pending) != 1 || len(f.state.Done) != 0 || len(f.state.Counts) != 1 {
		t.Fatal("missing checkpoint prior to notification")
	}
	f.askErr = nil
	f.send(t, f.source)
	// Simulate a crash after Slack's message timestamp was stored but before
	// the final Done checkpoint was committed by the outer coordinator.
	f.restart(t)
	f.send(t, f.source)
	if len(f.parents) != 1 || len(f.samples) != 1 || len(f.asks) != 1 || len(f.state.Counts) != 1 || len(f.state.Pending) != 1 {
		t.Fatal("retry duplicated the question or activity")
	}
	choice := f.decision(t, "ST-B")
	f.selectErr = errors.New("retry ledger")
	if e := f.run.process(t.Context(), &f.state, choice, f.now, f.save); !errors.Is(e, f.selectErr) {
		t.Fatal(e)
	}
	f.restart(t)
	other := choice
	other.Choice = "ST-A"
	f.send(t, other)
	if len(f.choices) != 1 || len(f.closes) != 0 {
		t.Fatal("another selection overrode persisted choice")
	}
	f.selectErr = nil
	f.send(t, choice)
	if len(f.choices) != 2 || f.choices[1] != "ST-B" || len(f.closes) != 1 || len(f.state.Pending) != 0 {
		t.Fatal("original selection did not recover")
	}
}

func TestProdStateDailyBoundariesAndOnce(t *testing.T) {
	f := newProdProcess()
	until := f.now
	from := until.Add(-24 * time.Hour)
	f.state.Counts = map[string]prodCount{
		"early": {When: from.Unix() - 1, Person: "A", Card: true},
		"first": {When: from.Unix(), Person: "A", New: true, Practice: true},
		"again": {When: until.Unix() - 1, Person: "A", New: true, Practice: true},
		"other": {When: until.Unix() - 5, Person: "B", Practice: true, Card: true},
		"next":  {When: until.Unix(), Person: "C", New: true},
	}
	f.state.Pending["p"] = pendingReview{Created: f.now.Unix()}
	daily := func(now time.Time) error { return f.run.daily(t.Context(), &f.state, now.UTC(), f.save) }
	if e := daily(until.Add(-time.Second)); e != nil || len(f.digests) != 0 {
		t.Fatal("not 9 AM yet")
	}
	f.summaryErr = errors.New("temporary summary outage")
	if e := daily(until); !errors.Is(e, f.summaryErr) || f.state.Delivered != "" {
		t.Fatal("failed summary marked delivered")
	}
	f.summaryErr = nil
	if e := daily(until); e != nil {
		t.Fatal(e)
	}
	f.restart(t)
	if e := daily(until.Add(time.Hour)); e != nil {
		t.Fatal(e)
	}
	want := recruit.Daily{New: 1, Practice: 2, Cards: 1, Pending: 1, Activities: 3, From: from, Until: until}
	if len(f.digests) != 1 || f.digests[0] != want || f.state.Delivered != "2027-01-02" {
		t.Fatalf("bad daily window %+v", f.digests)
	}
	if e := daily(until.AddDate(0, 0, 1)); e != nil || len(f.digests) != 2 || f.digests[1].New != 1 || f.digests[1].Activities != 1 {
		t.Fatalf("next window %+v %v", f.digests, e)
	}
}

func TestProdStateRetention(t *testing.T) {
	f := newProdProcess()
	for _, i := range []struct {
		k      string
		offset int64
	}{{"old", -1}, {"edge", 0}} {
		cutoff := func(days int) int64 { return f.now.AddDate(0, 0, -days).Unix() + i.offset }
		f.state.Done[i.k] = cutoff(8)
		f.state.Threads[i.k] = prodContext{Seen: cutoff(30)}
		f.state.Pending[i.k] = pendingReview{Created: cutoff(14)}
		f.state.Counts[i.k] = prodCount{When: cutoff(3)}
	}
	f.state.prepare(f.now)
	if len(f.state.Done) != 1 || f.state.Done["edge"] == 0 || len(f.state.Threads) != 1 || f.state.Threads["edge"].Seen == 0 || len(f.state.Pending) != 1 || f.state.Pending["edge"].Created == 0 || len(f.state.Counts) != 1 || f.state.Counts["edge"].When == 0 {
		t.Fatal("expiry cutoff drifted")
	}
}

func TestProdProcessProtectMixedThreadAndRetry(t *testing.T) {
	f := newProdProcess()
	f.send(t, f.source)
	j := f.source
	j.Thread, j.TS = f.source.TS, "1798848003.000008"
	j.Text = "もう一人、架空二郎も見学希望"
	f.reports[0].Name = "架空二郎"
	f.results[0] = recruit.RecordResult{ActivityID: "test-b", Profile: recruit.Profile{ID: "ST-B", Name: "架空 二郎"}}
	f.send(t, j)
	f.save()
	f.restart(t)
	j.TS, j.Text = "1798848003.000009", "この子も来週来るって"
	f.reports = nil
	f.send(t, j)
	if f.parents[2] != "" || !f.state.Threads[f.source.TS].Mixed {
		t.Fatal("pronoun was attached to the last of multiple players")
	}

	f = newProdProcess()
	f.ambiguous()
	f.send(t, f.source)
	stale := f.decision(t, "ST-B")
	f.selectErr = recruit.ErrConflict
	f.send(t, stale)
	f.restart(t)
	if f.state.Pending[stale.ReviewID].Choice != "" {
		t.Fatal("stale selection locked out other answers")
	}
	f.selectErr = nil
	f.send(t, f.decision(t, "skip"))
	if len(f.state.Pending) != 0 || len(f.closes) != 1 {
		t.Fatal("cannot skip after a stale choice")
	}
}
