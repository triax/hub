package slackbot

import (
	"encoding/json"
	"github.com/triax/hub/server/recruit"
	"strings"
	"testing"
)

func invitationReply(t *testing.T, reports ...invitationReport) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"reports": reports})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInvitationSourceTrace(t *testing.T) {
	bot, h, store, gpt := recruitTestBridge(t)
	reader := invitationReader{bot: bot, members: map[string]string{"新城": "U01", "西村": "U02"}}
	bot.Recruit.engine = recruit.NewEngine(store, reader, "U02", nil)
	steps := []struct{ msg, kind, inviter, day, ts string }{
		{"佐藤が青葉大の青木直くんを誘ったよ！", "声かけ済み", "佐藤", "", "1700000001.000023"},
		{"本人も興味あるって！", "興味あり", "", "", "1700000002.000023"},
		{"1/10なら練習に行けそうとのこと。", "練習参加予定", "", "1/10", "1700000003.000023"},
		{"1/17の練習に参加確定！", "練習参加予定", "", "1/17", "1700000004.000023"},
		{"練習参加日が1/17から1/24に変更で確定！", "日程変更", "", "1/24", "1700000005.000023"},
	}
	for i, a := range steps {
		gpt.reply = invitationReply(t, invitationReport{Name: "青木直", FullName: true, University: "青葉大", Kind: a.kind, Inviter: a.inviter, Practice: a.day, Quote: a.msg})
		p := recruitEvent(a.msg)
		p.Event["ts"] = a.ts
		if i > 0 {
			p.Event["thread_ts"] = steps[0].ts
			p.Event["user"] = "U02"
		}
		for twice := 0; twice < 2; twice++ {
			if err := bot.Recruit.receive(t.Context(), p); err != nil {
				t.Fatal(i, err)
			}
		}
	}
	rows, _ := store.List(t.Context())
	got := rows[0]
	if got.Owner != "田中" || got.Progress != "返信待ち" || got.Contact != "" || len(h.posts) > 0 || len(gpt.requests) != len(steps) {
		t.Fatalf("unexpected edit or notification: %+v", got)
	}
	lines := strings.Split(got.Notes, "\n")
	if len(lines) != len(steps) {
		t.Fatal(lines)
	}
	for i, expect := range []string{"誘った人：佐藤", "興味あり", "候補日：1/10（未確定）", "練習日：1/17", "日程変更 ｜ 練習日：1/24"} {
		if !strings.Contains(lines[i], expect) || !strings.Contains(lines[i], steps[i].msg) || !strings.Contains(lines[i], "https://example.slack.com/archives/C01/p"+strings.ReplaceAll(steps[i].ts, ".", "")) {
			t.Fatal(lines[i])
		}
	}
	if !strings.Contains(lines[4], "親投稿 https://example.slack.com/archives/C01/p1700000001000023") || !strings.Contains(lines[4], "この返信 https://example.slack.com/archives/C01/p1700000005000023") {
		t.Fatal(lines[4])
	}
	if !strings.Contains(lines[0], "報告：新城") || !strings.Contains(lines[1], "報告：西村") || strings.Count(got.Notes, "誘った人：") != 1 {
		t.Fatal(got.Notes)
	}
}

func TestInvitationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		msg, kind, inviter, date, want string
		ask                            bool
	}{
		{"青木直さんを誘いました", "声かけ済み", "投稿者", "", "新城", false},
		{"青木直さんに声をかけたと聞きました", "声かけ済み", "", "", "", false},
		{"青木直さんが興味あるそうです", "興味あり", "田中", "", "", false},
		{"青木直さんが1/17に参加確定", "練習参加予定", "", "1/24", "", false},
		{"青木直さんが11/17に参加確定", "練習参加予定", "", "1/17", "", false},
		{"青木直さんが2/30に参加確定", "練習参加予定", "", "2/30", "", false},
		{"青木直さんが来週の日曜に参加確定", "練習参加予定", "", "来週の日曜", "", false},
		{"青木直さんは1月17日の練習をキャンセル", "参加見送り", "", "1月17日", "", false},
	} {
		a := invitationReport{Name: "青木直", FullName: true, Kind: tc.kind, Inviter: tc.inviter, Practice: tc.date, Quote: tc.msg}
		gpt := &fakeChatGPT{reply: invitationReply(t, a)}
		r := invitationReader{bot: Bot{ChatGPT: gpt}, members: map[string]string{"新城": "U01"}}
		facts, err := r.ExtractRecruit(t.Context(), recruit.Source{User: "U01", Text: tc.msg + "\n090-1111-1111 <@U000> https://example.org"})
		if err != nil || len(facts) != 1 || facts[0].Invitation.Inviter != tc.want || (facts[0].Question != "") != tc.ask {
			t.Errorf("%s: %+v %v", tc.msg, facts, err)
		}
		if tc.kind == "練習参加予定" && facts[0].Invitation.Practice != "" {
			t.Fatal("unsupported date")
		}
		for _, secret := range []string{"090-1111", "U000", "U01", "example.org"} {
			if strings.Contains(gpt.requests[0].User, secret) {
				t.Fatal("metadata leak")
			}
		}
	}
}

func TestInvitationRegisterReview(t *testing.T) {
	bot, _, store, gpt := recruitTestBridge(t)
	r := invitationReader{bot: bot}
	e := recruit.NewEngine(store, r, "U02", nil)
	s := recruit.Source{Team: "T01", Channel: "C01", User: "U01", TS: "1700000001.000023", URL: "https://example.slack.com/archives/C01/p1700000001000023", Text: "佐藤が白波大学の学生の小林晴くんを誘ったよ"}
	a := invitationReport{Name: "小林晴", FullName: true, Category: "学生", University: "白波大学", Kind: "声かけ済み", Inviter: "佐藤", Quote: s.Text}
	gpt.reply = invitationReply(t, a)
	out, err := e.Receive(t.Context(), s)
	rows, _ := store.List(t.Context())
	if err != nil || len(rows) != 1 || len(out.Requests) != 1 || out.Requests[0].Field != recruit.Registration {
		t.Fatal(out, err)
	}
	id := out.Requests[0].ID
	if _, err = e.Decide(t.Context(), id, "U01", "approve"); err != recruit.ErrDenied {
		t.Fatal(err)
	}
	if _, err = e.Decide(t.Context(), id, "U02", "approve"); err != nil {
		t.Fatal(err)
	}
	rows, _ = store.List(t.Context())
	if len(rows) != 2 || !strings.Contains(rows[1].Notes, "誘った人：佐藤") || strings.Count(rows[1].Notes, s.URL) != 1 || rows[1].Progress != "" || rows[1].Owner != "" {
		t.Fatal(rows)
	}
}

func TestInvitationClarificationSource(t *testing.T) {
	bot, _, store, gpt := recruitTestBridge(t)
	e := recruit.NewEngine(store, invitationReader{bot: bot}, "U02", nil)
	s := recruit.Source{Team: "T01", Channel: "C01", User: "U01", TS: "1700000001.000023", URL: "https://example.slack.com/archives/C01/p1700000001000023", Text: "青木直さん、来週の練習に参加決まりました！"}
	reply := recruit.Source{Team: "T01", Channel: "C02", User: "U02", TS: "1700000002.000023", URL: "https://example.slack.com/archives/C02/p1700000002000023", Text: "1月17日で確定！"}
	a := invitationReport{Name: "青木直", FullName: true, Kind: "練習参加予定", Practice: "来週", Quote: s.Text, Question: "どの選手ですか？"}
	gpt.reply = invitationReply(t, a)
	out, err := e.Receive(t.Context(), s)
	if err != nil || len(out.Requests) != 1 || out.Requests[0].Field != recruit.Clarify {
		t.Fatal(out, err)
	}
	a.Question = ""
	a.Supplement = reply.Text
	a.Practice = "1月17日"
	gpt.reply = invitationReply(t, a)
	if _, err = e.Answer(t.Context(), out.Requests[0].ID, reply); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.List(t.Context())
	for _, w := range []string{"練習日：1月17日", s.URL, reply.URL} {
		if !strings.Contains(rows[0].Notes, w) {
			t.Fatal(rows[0].Notes)
		}
	}
}
func TestInvitationMissingCategory(t *testing.T) {
	bot, _, store, gpt := recruitTestBridge(t)
	e := recruit.NewEngine(store, invitationReader{bot: bot}, "U02", nil)
	s := recruit.Source{Team: "T01", Channel: "C01", User: "U01", TS: "1700000001.000023", URL: "https://example.slack.com/archives/C01/p1700000001000023", Text: "佐藤が白波大の小林晴くんを誘ったよ"}
	gpt.reply = invitationReply(t, invitationReport{Name: "小林晴", FullName: true, Category: "学生", University: "白波大", Kind: "声かけ済み", Inviter: "佐藤", Quote: s.Text})
	out, err := e.Receive(t.Context(), s)
	rows, _ := store.List(t.Context())
	if err != nil || len(rows) != 1 || len(out.Requests) != 1 || out.Requests[0].Field != recruit.Clarify || !strings.Contains(out.Requests[0].Title, "学生ですか、社会人ですか") {
		t.Fatal(out, err)
	}
}
