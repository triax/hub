package slackbot

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/triax/hub/server/recruit"
)

func prodBlockFixture() recruit.Review {
	return recruit.Review{
		ID:         "rev_123-456",
		Source:     recruit.Source{Channel: "C123", TS: "1700000000.123456", URL: "https://example.slack.com/archives/C123/p1700000000123456"},
		Report:     recruit.Report{Name: "架空", Quote: "練習に来ました。"},
		Candidates: []recruit.Profile{{ID: "ST-1", Name: "架空 一郎", University: "一大学"}, {ID: "AD-2", Name: "架空 二郎", Team: "二クラブ"}},
	}
}

func TestProductionBlockRoundTrip(t *testing.T) {
	q := prodBlockFixture()
	title, b := productionQuestion(q)
	if len(b) != 3 || strings.Contains(title, "架空") {
		t.Fatalf("unexpected blocks %d or unsafe title %q", len(b), title)
	}
	msg := b[0].(*slack.SectionBlock).Text
	if msg.Type != slack.PlainTextType || !strings.Contains(msg.Text, "架空") || !strings.Contains(msg.Text, "練習に来ました") {
		t.Fatalf("bad prompt: %v", msg)
	}
	ref := b[1].(*slack.SectionBlock).Text
	if ref.Type != slack.MarkdownType || !strings.Contains(ref.Text, q.Source.URL) {
		t.Fatalf("missing source: %v", ref)
	}
	ab := b[2].(*slack.ActionBlock)
	choices := []string{"ST-1", "AD-2", "skip"}
	labels := []string{"一大学", "二クラブ", "変更しない"}
	if len(ab.Elements.ElementSet) != len(choices) {
		t.Fatal("wrong button count")
	}
	for i, element := range ab.Elements.ElementSet {
		btn := element.(*slack.ButtonBlockElement)
		if !strings.HasPrefix(btn.ActionID, "recruitprod_") || btn.Text.Type != slack.PlainTextType || !strings.Contains(btn.Text.Text, labels[i]) || btn.URL != "" {
			t.Fatalf("bad button: %v", btn)
		}
		cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions}
		cb.ActionCallback.BlockActions = []*slack.BlockAction{{BlockID: ab.BlockID, ActionID: btn.ActionID, Type: "button", Value: btn.Value}}
		id, choice, ok := productionChoice(cb)
		if !ok || id != q.ID || choice != choices[i] {
			t.Fatalf("bad selection %q %q %v", id, choice, ok)
		}
	}
}

func TestProductionBlockClarifyWithoutCandidates(t *testing.T) {
	q := prodBlockFixture()
	q.Candidates = nil
	for _, full := range []bool{false, true} {
		q.Report.Full = full
		title, b := productionQuestion(q)
		if !strings.Contains(title, "スレッド") || strings.Contains(title, "架空") || len(b) != 2 || !strings.Contains(b[0].(*slack.SectionBlock).Text.Text, "スレッド") {
			t.Fatal("clarification should use a thread reply without buttons or a name in push")
		}
		for _, block := range b {
			if block.BlockType() == slack.MBTAction {
				t.Fatal("unexpected approval action")
			}
		}
	}
}

func TestProductionBlockRejectMalformed(t *testing.T) {
	base := slack.BlockAction{Type: "button", BlockID: "recruitprod_r1", ActionID: "recruitprod_r1:skip", Value: "skip"}
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions}
	reject := func(acts ...*slack.BlockAction) {
		t.Helper()
		cb.ActionCallback.BlockActions = acts
		if id, ch, ok := productionChoice(cb); ok || id != "" || ch != "" {
			t.Fatalf("accepted invalid action %q %q", id, ch)
		}
	}
	reject()
	reject(nil)
	reject(&base, &base)
	for _, mutate := range []func(*slack.BlockAction){
		func(a *slack.BlockAction) { a.Value = "approve"; a.ActionID = a.BlockID + ":approve" },
		func(a *slack.BlockAction) { a.Value = "wrong" },
		func(a *slack.BlockAction) { a.Type = "static_select" },
		func(a *slack.BlockAction) { a.BlockID = "recruitprod_other" },
		func(a *slack.BlockAction) { a.ActionID = "recruit:0" },
		func(a *slack.BlockAction) { a.BlockID = "recruitprod_"; a.ActionID = a.BlockID + ":skip" },
		func(a *slack.BlockAction) { a.Value = "a|b"; a.ActionID = a.BlockID + ":" + a.Value },
		func(a *slack.BlockAction) { a.Value = ""; a.ActionID = a.BlockID + ":" },
	} {
		a := base
		mutate(&a)
		reject(&a)
	}
	cb.Type = slack.InteractionTypeViewSubmission
	reject(&base)
}

func TestProductionBlockSafety(t *testing.T) {
	q := prodBlockFixture()
	q.Report.Name = "<!channel>"
	q.Report.Quote = "\u202e<@UXXX>\n" + strings.Repeat("仮", 3500)
	q.Candidates[0].Name = strings.Repeat("長", 100)
	q.Source.URL += "|<!everyone>"
	title, b := productionQuestion(q)
	if len(b) != 2 || strings.Contains(title, "<") {
		t.Fatal("unverified link or fallback")
	}
	prompt := b[0].(*slack.SectionBlock).Text
	if prompt.Type != slack.PlainTextType || strings.Contains(prompt.Text, "\u202e") || utf8.RuneCountInString(prompt.Text) > 3000 {
		t.Fatal("unsafe message")
	}
	btn := b[1].(*slack.ActionBlock).Elements.ElementSet[0].(*slack.ButtonBlockElement)
	if utf8.RuneCountInString(btn.Text.Text) > 75 || !utf8.ValidString(btn.Text.Text) {
		t.Fatal("invalid button text")
	}
	q.Candidates[1] = q.Candidates[0]
	q.Candidates[1].ID = "AD-3"
	_, b = productionQuestion(q)
	actions := b[len(b)-1].(*slack.ActionBlock).Elements.ElementSet
	if len(actions) != 1 || actions[0].(*slack.ButtonBlockElement).Value != "skip" {
		t.Fatal("ambiguous players must not be selectable")
	}
}

func TestProductionBlockSummary(t *testing.T) {
	when := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	d := recruit.Daily{New: 1, Practice: 2, Cards: 3, Activities: 4, Pending: 5, From: when.Add(-24 * time.Hour), Until: when}
	link := "https://docs.google.com/spreadsheets/d/TEST_1-2/edit#gid=43"
	got := productionSummary(d, link)
	for _, want := range []string{"2026/12/31 09:00", "2027/01/01 09:00", "新規登録 1人", "練習参加予定 2人", "名刺配布 3人", "活動履歴 4件", "未処理の確認 5件", "<" + link + "|"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, bad := range []string{"https://docs.google.com.example.org/spreadsheets/d/TEST/edit", link + "|wrong> <!channel>", "javascript:evil"} {
		if strings.Contains(productionSummary(d, bad), "<") {
			t.Fatal("unsafe sheet link")
		}
	}
}
