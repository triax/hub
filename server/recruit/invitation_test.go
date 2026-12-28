package recruit

import (
	"strings"
	"testing"
)

func TestInvitationLateParent(t *testing.T) {
	player, src, _ := example()
	reply := src
	reply.ThreadTS = src.TS
	reply.TS = "1798765201.000002"
	reply.URL = "https://example.slack.com/archives/C1/p1798765201000002?thread_ts=" + src.TS + "&cid=C1"
	reply.Parent = src.Text
	reply.Text = "1/24に変更です"
	f := Fact{Name: player.Name, FullName: true, Quote: reply.Text, Invitation: Invitation{Kind: "日程変更", Practice: "1/24"}}
	_, l, _ := start(t, []Player{player}, reply, f)
	notes := get(t, l).Notes
	if !strings.Contains(notes, reply.URL) || !strings.Contains(notes, src.URL) || loggedSource(notes, src.URL) || !loggedSource(notes, reply.URL) {
		t.Fatal(notes)
	}
	f.Quote = src.Text
	f.Invitation = Invitation{Kind: "練習参加予定", Practice: "1/17"}
	e := NewEngine(l, sample{f}, "U1", nil)
	if _, err := e.Receive(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	if !loggedSource(get(t, l).Notes, src.URL) {
		t.Fatal("a parent link suppressed a real report")
	}
	reply.ThreadTS = "x/invalid"
	if threadRoot(reply) != "" {
		t.Fatal("malformed link")
	}
}

func TestInvitationNeverChangesProgress(t *testing.T) {
	p, s, f := example()
	f.Invitation = Invitation{Kind: "練習参加予定", Practice: "1/17"}
	l := NewMemory(p)
	e := NewEngine(l, sample{f}, "U1", nil)
	if _, err := e.Receive(t.Context(), s); err != ErrInvalid || get(t, l) != p {
		t.Fatal("trace accepted an unrelated field")
	}
}
