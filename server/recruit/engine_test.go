package recruit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type sample []Fact

func (facts sample) ExtractRecruit(_ context.Context, _ Source) ([]Fact, error) { return facts, nil }
func example() (Player, Source, Fact) {
	p := Player{ID: "R-1", Name: "鈴木 陸", University: "青葉大学", Category: "学生", Progress: "返信待ち", Owner: "田中", Notes: "紹介あり"}
	s := Source{Team: "TDEMO", Channel: "C1", ChannelName: "demo", User: "U1", TS: "1798765200.000001", URL: "https://example.slack.com/archives/C1/p1798765200000001", Text: "青葉大の鈴木さんからLINEで返事があり、1/17の練習参加が確定。主担当は山田さんへ交代。"}
	f := Fact{Name: "鈴木", University: "青葉大", Quote: s.Text, Progress: "練習参加予定", Contact: "LINE", Current: true, Owner: "山田"}
	return p, s, f
}
func start(t *testing.T, rows []Player, s Source, f ...Fact) (*Engine, *Memory, Result) {
	t.Helper()
	l := NewMemory(rows...)
	e := NewEngine(l, sample(f), "U9", map[string]string{"田中": "U2", "山田": "U3"})
	r, err := e.Receive(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	return e, l, r
}
func get(t *testing.T, l *Memory) Player {
	t.Helper()
	r, err := l.List(t.Context())
	if err != nil || len(r) != 1 {
		t.Fatal(err, len(r))
	}
	return r[0]
}

func TestIndependentChanges(t *testing.T) {
	for _, tc := range []struct {
		name               string
		alreadyI, alreadyJ bool
		expected           int
	}{
		{"both", false, false, 2}, {"progress", false, true, 1}, {"owner", true, false, 1}, {"recorded", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s, f := example()
			if tc.alreadyI {
				p.Progress = f.Progress
			}
			if tc.alreadyJ {
				p.Owner = f.Owner
			}
			e, l, r := start(t, []Player{p}, s, f)
			if len(r.Requests) != tc.expected {
				t.Fatal(r)
			}
			stored := get(t, l)
			if stored.Contact != "LINE" || stored.Owner != p.Owner || stored.Progress != p.Progress || !strings.HasPrefix(stored.Notes, "紹介あり\n") || !strings.Contains(stored.Notes, s.URL) || !strings.Contains(stored.Notes, "#demo") {
				t.Fatal(stored)
			}
			for _, q := range r.Requests {
				action := "approve"
				if q.Field == Owner {
					if q.Actor != "U9" {
						t.Fatal(q)
					}
					action = "skip"
				} else if q.Actor != currentActor(p, e) {
					t.Fatal(q.Actor)
				}
				if _, err := e.Decide(t.Context(), q.ID, "Uwrong", action); !errors.Is(err, ErrDenied) {
					t.Fatal(err)
				}
				if _, err := e.Decide(t.Context(), q.ID, q.Actor, "override"); !errors.Is(err, ErrInvalid) {
					t.Fatal(err)
				}
				if _, err := e.Decide(t.Context(), q.ID, q.Actor, action); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Decide(t.Context(), q.ID, q.Actor, action); !errors.Is(err, ErrExpired) {
					t.Fatal(err)
				}
			}
			a := get(t, l)
			if a.Progress != f.Progress || a.Owner != p.Owner {
				t.Fatal(a)
			}
		})
	}
}
func TestManualEditWinsAndNoImplicitApproval(t *testing.T) {
	p, s, f := example()
	e, l, r := start(t, []Player{p}, s, f)
	if err := l.Change(t.Context(), p.ID, Progress, p.Progress, "練習参加済み"); err != nil {
		t.Fatal(err)
	}
	if err := l.Change(t.Context(), p.ID, Owner, p.Owner, "別の担当"); err != nil {
		t.Fatal(err)
	}
	for _, q := range r.Requests {
		out, err := e.Decide(t.Context(), q.ID, q.Actor, "approve")
		if err != nil || !strings.Contains(strings.Join(out.History, ""), "手入力") {
			t.Fatal(out, err)
		}
	}
	if a := get(t, l); a.Progress != "練習参加済み" || a.Owner != "別の担当" {
		t.Fatal(a)
	}
}
func TestReassignProgressAndExpire(t *testing.T) {
	p, s, f := example()
	e, l, r := start(t, []Player{p}, s, f)
	if _, err := e.Decide(t.Context(), r.Requests[1].ID, "U9", "approve"); err != nil {
		t.Fatal(err)
	}
	next, err := e.Decide(t.Context(), r.Requests[0].ID, "U2", "approve")
	if err != nil || len(next.Requests) != 1 || next.Requests[0].Actor != "U3" || get(t, l).Progress != p.Progress {
		t.Fatal(next, err)
	}
	e.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	if _, err = e.Decide(t.Context(), next.Requests[0].ID, "U3", "approve"); !errors.Is(err, ErrExpired) {
		t.Fatal(err)
	}
}
func TestNoWriteUntilIdentified(t *testing.T) {
	p, s, f := example()
	other := p
	other.ID = "R-2"
	other.Name = "鈴木 空"
	other.University = "港大学"
	f.University = ""
	s.Text = "鈴木さんからLINEで返事"
	f.Quote = s.Text
	e, l, r := start(t, []Player{p, other}, s, f)
	if len(r.Requests) != 1 || r.Requests[0].Field != Identity {
		t.Fatal(r)
	}
	rows, _ := l.List(t.Context())
	if rows[0] != p || rows[1] != other {
		t.Fatal(rows)
	}
	q := r.Requests[0]
	if _, err := e.Decide(t.Context(), q.ID, "U9", "pick:R-3"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	out, err := e.Decide(t.Context(), q.ID, "U9", "pick:R-2")
	if err != nil || len(out.Requests) != 2 {
		t.Fatal(out, err)
	}
	rows, _ = l.List(t.Context())
	if rows[0] != p || !strings.Contains(rows[1].Notes, s.URL) {
		t.Fatal(rows)
	}
}
func TestNewPlayerRequiresSeparateApprovals(t *testing.T) {
	for _, category := range []string{"学生", "社会人"} {
		t.Run(category, func(t *testing.T) {
			_, s, f := example()
			f.Category = category
			f.Name = "鈴木 陸"
			f.FullName = true
			f.New = true
			if category == "社会人" {
				f.Team = "東クラブ"
			}
			e, l, r := start(t, nil, s, f)
			if len(r.Requests) != 1 || r.Requests[0].Field != Registration {
				t.Fatal(r)
			}
			if rows, _ := l.List(t.Context()); len(rows) != 0 {
				t.Fatal(rows)
			}
			out, err := e.Decide(t.Context(), r.Requests[0].ID, "U9", "approve")
			if err != nil || len(out.Requests) != 2 {
				t.Fatal(err, out)
			}
			a := get(t, l)
			if a.ID == "" || a.Category != category || a.Owner != "" || a.Progress != "" || strings.Count(a.Notes, s.URL) != 1 || a.Contact != "LINE" {
				t.Fatal(a)
			}
		})
	}
}
func TestNewPlayerRecheckedBeforeInsert(t *testing.T) {
	p, s, f := example()
	f.Name = p.Name
	f.Category = "学生"
	f.New = true
	f.FullName = true
	e, l, r := start(t, nil, s, f)
	p.Owner = ""
	p.Progress = ""
	if err := l.Register(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Decide(t.Context(), r.Requests[0].ID, "U9", "approve"); err != nil {
		t.Fatal(err)
	}
	if get(t, l) != p {
		t.Fatal("duplicate registration")
	}
}
func TestSafeContactAndDuplicateEvents(t *testing.T) {
	p, s, f := example()
	e, l, _ := start(t, []Player{p}, s, f)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := e.Receive(t.Context(), s)
			if err != nil || len(out.Requests) > 0 {
				t.Error(err, out)
			}
		}()
	}
	wg.Wait()
	if strings.Count(get(t, l).Notes, s.URL) != 1 {
		t.Fatal("duplicate source")
	}
	old := s
	old.TS = "1798765100.000001"
	old.URL = "https://example.slack.com/archives/C1/p1798765100000001"
	f.Contact = "インスタ公式"
	e.ai = sample{f}
	if _, err := e.Receive(t.Context(), old); err != nil || get(t, l).Contact != "LINE" {
		t.Fatal(err)
	}
	newer := s
	newer.TS = "1798765300.000001"
	newer.URL = "https://example.slack.com/archives/C1/p1798765300000001"
	if _, err := e.Receive(t.Context(), newer); err != nil || get(t, l).Contact != "インスタ公式" {
		t.Fatal(err)
	}
	p.Contact = "メール（HP問い合わせ）"
	_, manual, _ := start(t, []Player{p}, s, f)
	if get(t, manual).Contact != p.Contact {
		t.Fatal("manual contact overwritten")
	}
}
func TestNoChangesWithMissingEvidence(t *testing.T) {
	p, s, f := example()
	_, l, r := start(t, []Player{p}, s)
	if get(t, l) != p || len(r.Requests) != 0 {
		t.Fatal("unrelated")
	}
	f.Question = "参加日が決まりましたか？"
	_, l, r = start(t, []Player{p}, s, f)
	if get(t, l) != p || len(r.Requests) != 1 || r.Requests[0].Field != Clarify {
		t.Fatal(r)
	}
	f.Question = ""
	f.University = "北大学"
	_, l, r = start(t, []Player{p}, s, f)
	if get(t, l) != p || r.Requests[0].Field != Clarify {
		t.Fatal(r)
	}
	for _, mode := range []string{"url", "enum", "quote"} {
		_, s, f := example()
		switch mode {
		case "url":
			s.URL = "https://example.org/bad"
		case "enum":
			f.Progress = "架空"
		case "quote":
			f.Quote = "架空の発言"
		}
		l := NewMemory(p)
		if _, err := NewEngine(l, sample{f}, "U9", nil).Receive(t.Context(), s); !errors.Is(err, ErrInvalid) || get(t, l) != p {
			t.Fatal(err)
		}
	}
}

func TestUncertainSurnameNeverWritesBeforeIdentification(t *testing.T) {
	for _, name := range []string{"鈴木田 陸", "鈴木陸"} {
		t.Run(name, func(t *testing.T) {
			p, s, f := example()
			p.Name = name
			_, l, r := start(t, []Player{p}, s, f)
			if len(r.Requests) != 1 || r.Requests[0].Field != Identity || get(t, l) != p {
				t.Fatal("a prefix alone must not authorize a note or contact update", r)
			}
		})
	}
}
