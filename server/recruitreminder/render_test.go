package recruitreminder

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func renderTargets() Targets {
	return Targets{
		Leads:   [2]string{"U00000001", "U00000002"},
		Members: map[string]string{"幹部甲": "U00000001", "幹部丁": "U00000002", "担当乙": "U00000003", "担当丙": "W00000004"},
		URL:     "https://docs.google.com/spreadsheets/d/test-only/edit#gid=12",
	}
}

func assertNotice(t *testing.T, post Post, reply bool, tags []string, want ...string) {
	t.Helper()
	got := regexp.MustCompile(`<@[^>]*>`).FindAllString(post.Text, -1)
	if post.Reply != reply || !slices.Equal(got, tags) {
		t.Fatalf("got reply=%t tags=%v; want %t %v\n%s", post.Reply, got, reply, tags, post.Text)
	}
	for _, s := range append(want, "<"+renderTargets().URL+"|進捗管理台帳を開く>") {
		if !strings.Contains(post.Text, s) {
			t.Errorf("missing %q in %q", s, post.Text)
		}
	}
	if strings.ContainsAny(post.Text, "*_~\x60") || strings.Contains(post.Text, "テスト・対応不要") || utf8.RuneCountInString(post.Text) > 4000 {
		t.Errorf("unexpected formatting or size: %q", post.Text)
	}
}

func TestRenderSummaryRoles(t *testing.T) {
	now := time.Date(2027, 1, 4, 18, 0, 0, 0, JST)
	rows := []Person{
		{ID: "01", Name: "選手Ａ", Status: "連絡中（LINE）", Owners: []string{"担当乙", "担当乙", "担当丙", "幹部丁"}, Action: "食事をする", Date: now.AddDate(0, 0, -1)},
		{ID: "02", Name: "選手Ｂ", Status: "練習参加済", Action: "次アクション未定", Owners: []string{"幹部甲"}},
		{ID: "03", Name: "選手Ｃ", Status: "練習参加済", Action: "練習参加する", Owners: []string{"チャンネル外"}},
		{ID: "04", Name: "選手Ｄ", Status: "連絡中（メール）"},
		{ID: "05", Name: "選手Ｅ", Status: "連絡中（インスタ）", Action: "練習参加する", Date: now.AddDate(0, 0, 2)},
		{ID: "06", Name: "選手Ｆ", Status: "入部済"},
	}
	p := Select(now, Summary, rows)
	posts := Render(p, renderTargets(), map[string]string{"02": "次の練習の話はできましたか？"})
	if len(posts) != 5 {
		t.Fatalf("expected parent and four replies: %#v", posts)
	}
	assertNotice(t, posts[0], false, []string{"<@U00000001>", "<@U00000002>"}, "リクルート定例前サマリー", "1/4（月）", "選手は4名", "練習参加予定は1名", "連絡中 3名", "練習参加済 2名", "入部済 1名")
	if strings.Contains(posts[0].Text, "選手Ａ") {
		t.Error("player names belong only in replies")
	}
	assertNotice(t, posts[1], true, []string{"<@U00000003>", "<@W00000004>"}, "選手Ａ", "1/3（日）", "食事予定", "担当乙・担当丙・幹部丁")
	assertNotice(t, posts[2], true, nil, "選手Ｂ", "担当 幹部甲", "次の練習の話はできましたか？")
	assertNotice(t, posts[3], true, nil, "選手Ｃ", "練習の日程未定", "チャンネル外（通知先を要確認）")
	assertNotice(t, posts[4], true, nil, "選手Ｄ", "主担当未設定", "連絡中（メール）")
}
func TestRenderRegularOwnersAndFollowup(t *testing.T) {
	date := time.Date(2027, 1, 4, 0, 0, 0, 0, JST)
	for _, tc := range []struct {
		kind         Kind
		title, match string
	}{
		{Week, "今週の練習参加予定", "1/10（日）"},
		{Eve, "明日の練習参加予定", "持ち物"},
		{Meal, "昨日の食事", "相談できましたか？"},
		{Follow, "本日の練習", "相談できましたか？"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			r := Person{ID: "a", Name: "選手Ａ", Position: "LB", Owners: []string{"担当乙", "幹部甲", "担当乙", "未登録"}, Date: date}
			posts := Render(Plan{Kind: tc.kind, Day: date, List: []Person{r}}, renderTargets(), map[string]string{"a": "相談できましたか？"})
			if len(posts) != 1 {
				t.Fatal(posts)
			}
			assertNotice(t, posts[0], false, []string{"<@U00000001>", "<@U00000002>", "<@U00000003>"}, tc.title, tc.match, "選手Ａ（LB）", "1/4（月）", "担当乙・幹部甲・未登録（通知先を要確認）")
		})
	}
}
func TestRenderNeutralizesUntrustedText(t *testing.T) {
	targets := renderTargets()
	targets.Members["誤設定"] = "U00000000><!channel"
	people := []Person{{ID: "1", Name: "*候補* <@U00000000>\n<!channel> @here", Position: "www.example.com", Owners: []string{"誤設定"}, Note: "台帳のみの内容"}, {Name: "別の選手"}}
	qs := map[string]string{"1": "<https://invalid.example|偽リンク> を開く", "": "IDなし用の誤った質問"}
	posts := Render(Plan{Kind: Follow, List: people}, targets, qs)
	if len(posts) != 1 {
		t.Fatal(posts)
	}
	assertNotice(t, posts[0], false, []string{"<@U00000001>", "<@U00000002>"}, "実際に参加できましたか？", "通知先を要確認")
	for _, bad := range []string{"<!channel>", "@here", "www.example.com", "台帳のみの内容", "偽リンク", "IDなし用の誤った質問"} {
		if strings.Contains(posts[0].Text, bad) {
			t.Errorf("found %s in %q", bad, posts[0].Text)
		}
	}
}
func TestRenderSummaryChunksKeepOwnersLocal(t *testing.T) {
	var rows []Person
	for i := 0; i < 11; i++ {
		owner := "担当乙"
		if i == 10 {
			owner = "担当丙"
		}
		rows = append(rows, Person{Name: fmt.Sprintf("候補%02d", i), Status: "練習参加済", Owners: []string{owner}})
	}
	posts := Render(Select(time.Now(), Summary, rows), renderTargets(), nil)
	if len(posts) != 3 {
		t.Fatal(posts)
	}
	assertNotice(t, posts[1], true, []string{"<@U00000003>"}, "1〜10人目", "候補00", "候補09")
	assertNotice(t, posts[2], true, []string{"<@W00000004>"}, "11人目", "候補10")
}
func TestRenderNoEmptyNotifications(t *testing.T) {
	for _, kind := range []Kind{Summary, Week, Meal, Eve, Follow, "unknown"} {
		if got := Render(Plan{Kind: kind}, renderTargets(), nil); len(got) > 0 {
			t.Errorf("unexpected %s notification: %v", kind, got)
		}
	}
	posts := Render(Plan{Kind: Summary, Counts: [5]int{1}}, renderTargets(), nil)
	if len(posts) != 1 || posts[0].Reply || strings.Contains(posts[0].Text, "スレッド") {
		t.Fatalf("summary without details: %v", posts)
	}
}
