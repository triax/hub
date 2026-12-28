package slackbot

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/slack-go/slack"
	"github.com/triax/hub/server/recruit"
)

const prodReviewPrefix = "recruitprod_"

var (
	prodReviewKey = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,115}$`)
	prodSourceURL = regexp.MustCompile(`^https://[a-zA-Z0-9-]+\.slack\.com/archives/([CG][A-Z0-9]+)/p([0-9]{16})(?:\?thread_ts=[0-9]{10}\.[0-9]{6}&cid=[CG][A-Z0-9]+)?$`)
	prodSheetURL  = regexp.MustCompile(`^https://docs\.google\.com/spreadsheets/d/[A-Za-z0-9_-]+(?:/edit)?(?:\?gid=[0-9]+)?(?:#gid=[0-9]+)?$`)
)

// Generated names, excerpts and spreadsheet contents are never Slack markup.
// Drop formatting controls as well so an excerpt cannot visually reorder a button.
func prodPlainValue(raw string, limit int) string {
	raw = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, raw)
	return truncateRunes(strings.Join(strings.Fields(raw), " "), limit)
}

func productionQuestion(q recruit.Review) (string, []slack.Block) {
	// Fallback text also appears in push notifications; keep it free of personal data.
	title := "リクルート｜選手の確認"
	name := prodPlainValue(q.Report.Name, 64)
	if name == "" {
		name = prodPlainValue(q.Report.Family+" "+q.Report.Given, 64)
	}
	if name == "" {
		name = "この選手"
	} else {
		name += "さん"
	}
	prompt := name + "の報告です。どの選手の記録に残しますか？"
	if len(q.Candidates) == 0 {
		title = "リクルートの報告について、このスレッドで補足をお願いします。"
		prompt = name + "の件で、確認できた内容をこのスレッドで教えてもらえますか？"
		if !q.Report.Full {
			prompt = "どの選手のことか、フルネームと大学名か所属チームをこのスレッドで教えてもらえますか？"
		}
	}
	if quote := prodPlainValue(q.Report.Quote, 240); quote != "" {
		prompt += "\n報告の抜粋　" + quote
	}
	blocks := []slack.Block{recruitPlain(prompt)}
	src := q.Source
	if parts := prodSourceURL.FindStringSubmatch(src.URL); parts != nil && parts[1] == src.Channel && parts[2] == strings.ReplaceAll(src.TS, ".", "") {
		ref := slack.NewTextBlockObject(slack.MarkdownType, "<"+src.URL+"|元の投稿を開く>", false, false)
		blocks = append(blocks, slack.NewSectionBlock(ref, nil, nil))
	}
	if len(q.Candidates) == 0 || !prodReviewKey.MatchString(q.ID) {
		return title, blocks
	}
	blockID := prodReviewPrefix + q.ID
	var buttons []slack.BlockElement
	add := func(choice, label string) {
		text := slack.NewTextBlockObject(slack.PlainTextType, truncateRunes(label, 75), false, false)
		button := slack.NewButtonBlockElement(blockID+":"+choice, choice, text)
		buttons = append(buttons, button)
	}
	if len(q.Candidates) > 24 {
		// One actions block accepts at most 25 elements, including "skip".
		blocks = append(blocks, recruitPlain("候補が多いため、氏名と所属を確認してから再度報告してください。"))
	} else {
		seen := make(map[string]bool)
		labels := make(map[string]bool)
		for _, p := range q.Candidates {
			if !prodReviewKey.MatchString(p.ID) || p.ID == "approve" || p.ID == "skip" || seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			label := prodPlainValue(p.Name, 30)
			if label == "" {
				continue
			}
			org := prodPlainValue(p.Team, 23)
			if org == "" {
				org = prodPlainValue(p.University, 23)
			}
			if org != "" {
				label += "（" + org + "）"
			}
			if labels[label] {
				// Identical buttons would make a guess look like a verified choice.
				buttons = nil
				blocks = append(blocks, recruitPlain("同じ氏名と所属の候補がいます。台帳で本人を確認してください。"))
				break
			}
			labels[label] = true
			add(p.ID, label)
		}
	}
	add("skip", "変更しない")
	return title, append(blocks, slack.NewActionBlock(blockID, buttons...))
}

// Parse only this app's button format. The receiver must also verify Slack's
// signature, the actor's role, channel, stored message timestamp and allowed
// choices, and consume the pending review atomically.
func productionChoice(cb slack.InteractionCallback) (id string, choice string, ok bool) {
	if cb.Type != slack.InteractionTypeBlockActions || len(cb.ActionCallback.BlockActions) != 1 || len(cb.ActionCallback.AttachmentActions) != 0 {
		return "", "", false
	}
	a := cb.ActionCallback.BlockActions[0]
	if a == nil || a.Type != "button" || !strings.HasPrefix(a.BlockID, prodReviewPrefix) {
		return "", "", false
	}
	id = strings.TrimPrefix(a.BlockID, prodReviewPrefix)
	if a.Value == "approve" || !prodReviewKey.MatchString(id) || !prodReviewKey.MatchString(a.Value) || a.ActionID != a.BlockID+":"+a.Value {
		return "", "", false
	}
	return id, a.Value, true
}

func productionSummary(d recruit.Daily, sheetURL string) string {
	jst := time.FixedZone("JST", 9*60*60)
	until := d.Until.In(jst)
	from := d.From.In(jst)
	if until.Sub(from) != 24*time.Hour {
		from = until.Add(-24 * time.Hour)
	}
	summary := fmt.Sprintf("*リクルート日報｜直近24時間*\n%s 〜 %s（日本時間）\n新規登録 %d人　練習参加予定 %d人\n名刺配布 %d人　活動履歴 %d件　未処理の確認 %d件",
		from.Format("2006/01/02 15:04"), until.Format("2006/01/02 15:04"), d.New, d.Practice, d.Cards, d.Activities, d.Pending)
	if prodSheetURL.MatchString(sheetURL) {
		summary += "\n<" + sheetURL + "|進捗管理台帳を開く>"
	}
	return summary
}
