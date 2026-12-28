package recruit

import (
	"net/url"
	"strings"
	"unicode"
)

// Invitation describes a report, not the player's progress or primary contact.
// Dates keep the author's wording, so an omitted year is never inferred.
type Invitation struct {
	Kind, Inviter, Reporter, Practice string
}

func (v Invitation) valid(f Fact) bool {
	if v.Kind == "" {
		return v == (Invitation{})
	}
	// The trace path is allowed to append a note or ask for identity/registration.
	if f.Progress != "" || f.Owner != "" || f.Contact != "" || f.Current {
		return false
	}
	for _, s := range []string{v.Inviter, v.Reporter, v.Practice} {
		if strings.ContainsAny(s, "<>｜|") || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return false
		}
	}
	switch v.Kind {
	case "練習参加予定", "日程変更", "練習参加済み":
		return true
	case "日程調整中", "参加見送り", "声かけ済み", "興味あり", "補足":
		return true
	}
	return false
}

func (v Invitation) line(s Source, f Fact, when, channel string) string {
	reporter := v.Reporter
	if reporter == "" {
		reporter = s.User
	}
	fields := []string{when, v.Kind}
	if v.Inviter != "" {
		fields = append(fields, "誘った人："+v.Inviter)
	} else if v.Kind == "声かけ済み" {
		fields = append(fields, "誘った人：未確認")
	}
	switch v.Kind {
	case "練習参加予定", "日程変更":
		if v.Practice != "" {
			fields = append(fields, "練習日："+v.Practice)
		} else {
			fields = append(fields, "練習日：日付未確認")
		}
	case "練習参加済み":
		if v.Practice != "" {
			fields = append(fields, "参加日："+v.Practice)
		}
	case "日程調整中":
		if v.Practice != "" {
			fields = append(fields, "候補日："+v.Practice+"（未確定）")
		} else {
			fields = append(fields, "練習日：未確定")
		}
	case "参加見送り":
		if v.Practice != "" {
			fields = append(fields, "見送り日："+v.Practice)
		}
	}
	fields = append(fields, "報告："+reporter+" / Slack "+channel, "「"+strings.Join(strings.Fields(f.Quote), " ")+"」")
	// Keep the exact reply permalink. Older parent messages can predate collection.
	if parent := threadRoot(s); parent != "" {
		fields = append(fields, "この返信 "+s.URL, "親投稿 "+parent)
	} else {
		fields = append(fields, "元の発言 "+s.URL)
	}
	if s.ClarificationURL != "" {
		fields = append(fields, "補足の返信 "+s.ClarificationURL)
	}
	return strings.Join(fields, " ｜ ")
}

func threadRoot(s Source) string {
	if s.ThreadTS == "" || s.ThreadTS == s.TS || s.Parent == "" {
		return ""
	}
	link, err := url.Parse(s.URL)
	if err != nil {
		return ""
	}
	root := s
	root.TS = s.ThreadTS
	root.URL = "https://" + link.Host + "/archives/" + s.Channel + "/p" + strings.ReplaceAll(s.ThreadTS, ".", "")
	if !validSource(root) {
		return ""
	}
	return root.URL
}

// A parent link saved with a reply is not a record of the parent's contents.
func loggedSource(notes, link string) bool {
	if !strings.Contains(notes, link) {
		return false
	}
	for _, line := range strings.Split(notes, "\n") {
		current, _, _ := strings.Cut(line, " ｜ 親投稿 https://")
		if strings.Contains(current, link) {
			return true
		}
	}
	return false
}
