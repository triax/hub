package recruitreminder

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var summaryTopics = [4]string{
	"🔴 予定日を過ぎたままの選手",
	"🔴 練習参加後、次のアクションが未定",
	"🟡 練習・食事の日程が未定",
	"🟡 連絡中で次のアクションが未定",
}

// Only trusted member IDs and the ledger URL become Slack markup. Sheet
// values (including owner display names) and AI output are always plain text.
var (
	renderURL   = regexp.MustCompile(`^https://docs\.google\.com/spreadsheets/d/[a-zA-Z0-9_-]+(/edit)?([?#][a-zA-Z0-9_=&#?-]+)?$`)
	renderPlain = strings.NewReplacer(
		"<", "＜", ">", "＞", "&", "＆", "|", "｜", "@", "＠", "#", "＃",
		"*", "＊", "_", "＿", "~", "～", "\x60", "｀", ":", "：", ".", "．",
	)
)

func renderField(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max-1]) + "…"
	}
	return renderPlain.Replace(s)
}

func noticeDate(t time.Time) string {
	if t.IsZero() {
		return "日程未定"
	}
	t = t.In(JST)
	return t.Format("1/2") + "（" + [...]string{"日", "月", "火", "水", "木", "金", "土"}[t.Weekday()] + "）"
}

func noticeText(title string, ids []string, body, url string) string {
	parts := []string{title}
	seen := map[string]bool{}
	var tags []string
	for _, id := range ids {
		if memberIDPattern.MatchString(id) && !seen[id] {
			seen[id] = true
			tags = append(tags, "<@"+id+">")
		}
	}
	if len(tags) != 0 {
		parts = append(parts, strings.Join(tags, " "))
	}
	parts = append(parts, body)
	if len(url) <= 512 && renderURL.MatchString(url) {
		parts = append(parts, "\n<"+strings.ReplaceAll(url, "&", "&amp;")+"|進捗管理台帳を開く>")
	}
	return strings.Join(parts, "\n")
}

func summaryParent(p Plan, t Targets) Post {
	n := 0
	var topics strings.Builder
	for i, group := range p.Groups {
		n += len(group)
		fmt.Fprintf(&topics, "%s　%d名\n", summaryTopics[i], len(group))
	}
	c := p.Counts
	guide := "定例までにスレッドの該当選手を確認し、進捗管理台帳を更新してください。"
	if n == 0 {
		guide = "今週は個別の確認事項はありません。"
	}
	body := fmt.Sprintf("定例で確認したい選手は%d名です。今週の練習参加予定は%d名です。\n\n確認したいこと\n%s\n全体の状況\n連絡中 %d名（インスタ %d・LINE %d・メール %d）\n練習参加済 %d名　｜　入部済 %d名\n\n%s",
		n, p.WeekTotal, topics.String(), c[0]+c[1]+c[2], c[0], c[1], c[2], c[3], c[4], guide)
	return Post{Text: noticeText("📊 リクルート定例前サマリー｜"+noticeDate(p.Day), t.Leads[:], body, t.URL)}
}

func renderOwner(names []string, members map[string]string) (string, []string) {
	var display, ids []string
	seen := map[string]bool{}
	for _, key := range names {
		key = strings.TrimSpace(key)
		name := renderField(key, 25)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		if id := members[key]; memberIDPattern.MatchString(id) {
			ids = append(ids, id)
		} else {
			name += "（通知先を要確認）"
		}
		display = append(display, name)
	}
	if len(display) == 0 {
		return "主担当未設定（担当を決めてください）", nil
	}
	return "担当 " + renderField(strings.Join(display, "・"), 350), ids
}

func renderQuestion(r Person, qs map[string]string, fallback string) string {
	if r.ID != "" {
		q := strings.TrimSpace(qs[r.ID])
		if q != "" && !strings.ContainsAny(q, "<>@#*_~\x60|:＆&\r\n") && utf8.RuneCountInString(q) <= 130 {
			if safe := renderField(q, 130); safe != "" {
				return safe
			}
		}
	}
	return fallback
}

func renderLine(kind Kind, group int, r Person, t Targets, qs map[string]string) (string, []string) {
	name := renderField(r.Name, 44)
	if pos := renderField(r.Position, 18); pos != "" {
		name += "（" + pos + "）"
	}
	owner, ids := renderOwner(r.Owners, t.Members)
	row := name + "｜" + owner
	if kind != Summary {
		row = noticeDate(r.Date) + "　" + row
	}
	var detail string
	switch kind {
	case Meal:
		detail = renderQuestion(r, qs, "食事の様子や練習参加の意向はいかがでしたか？")
	case Follow:
		detail = renderQuestion(r, qs, "実際に参加できましたか？ 参加した場合、感触はいかがでしたか？")
	case Summary:
		action := "練習"
		if r.Action == planMeal {
			action = "食事"
		}
		switch group {
		case 0:
			detail = noticeDate(r.Date) + " " + action + "予定。" + renderQuestion(r, qs, "結果と次の予定を確認してください。")
		case 1:
			detail = renderQuestion(r, qs, "練習後に進展はありましたか？ 次の予定を確認してください。")
		case 2:
			detail = action + "の日程未定。" + renderQuestion(r, qs, "候補日は相談できましたか？")
		case 3:
			detail = renderField(r.Status, 22) + "。" + renderQuestion(r, qs, "その後の状況と次に声をかける時期を確認してください。")
		}
	}
	if detail != "" {
		row += "\n　" + detail
	}
	return "• " + row, ids
}

// A message only mentions the owners of rows in that message. Compute this
// again after each split, even when multiple people own the same candidate.
func renderPages(p Plan, t Targets, qs map[string]string, list []Person, group int, title, guide string) []Post {
	const perPage = 10
	var posts []Post
	for start := 0; start < len(list); {
		var lines, ids []string
		if p.Kind != Summary {
			ids = append(ids, t.Leads[:]...)
		}
		end := start
		size := 0
		for end < len(list) && end-start < perPage {
			line, people := renderLine(p.Kind, group, list[end], t, qs)
			weight := utf8.RuneCountInString(line) + 1 + len(people)*25
			if end > start && size+weight > 3000 {
				break
			}
			size += weight
			lines = append(lines, line)
			for _, id := range people {
				if p.Kind == Summary && (id == t.Leads[0] || id == t.Leads[1]) {
					continue
				}
				ids = append(ids, id)
			}
			end++
		}
		header := fmt.Sprintf("%s　%d名", title, len(list))
		if end-start == 1 && len(list) > 1 {
			header += fmt.Sprintf("（%d人目）", end)
		} else if start > 0 || end < len(list) {
			header += fmt.Sprintf("（%d〜%d人目）", start+1, end)
		}
		if guide != "" {
			lines = append(lines, "", guide)
		}
		posts = append(posts, Post{Text: noticeText(header, ids, strings.Join(lines, "\n"), t.URL), Reply: p.Kind == Summary})
		start = end
	}
	return posts
}

// Render tags both coordinators on the summary parent only. If either also
// owns a listed row, the reply still shows their name without a mention.
func Render(p Plan, t Targets, questions map[string]string) []Post {
	var title, guide string
	switch p.Kind {
	case Summary:
		if p.Empty() {
			return nil
		}
		posts := []Post{summaryParent(p, t)}
		for i, g := range p.Groups {
			posts = append(posts, renderPages(p, t, questions, g, i, summaryTopics[i], "")...)
		}
		return posts
	case Week:
		title = "🏈 今週の練習参加予定｜" + noticeDate(p.Day) + "〜" + noticeDate(p.Day.AddDate(0, 0, 6))
		guide = "集合時間・場所・持ち物の案内をお願いします。"
	case Eve:
		title = "📢 明日の練習参加予定"
		guide = "集合時間・場所・持ち物の案内は済んでいますか？"
	case Follow:
		title = "🏈 本日の練習参加フォロー"
		guide = "参加の有無と次の予定を台帳に記入してください。"
	case Meal:
		title = "🍽️ 昨日の食事のフォロー"
		guide = "食事の結果と次の予定を台帳に記入してください。"
	default:
		return nil
	}
	return renderPages(p, t, questions, p.List, -1, title, guide)
}
