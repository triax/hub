package sheets

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/triax/hub/server/recruit"
	"golang.org/x/text/unicode/norm"
	api "google.golang.org/api/sheets/v4"
)

const history = "リクルート活動履歴"
const historyMarker = "triax-recruit-v1 "
const unknownPlayer = "選手未特定"

var historyHeader = []string{"報告日時", "選手名", "大学・所属", "誘った人", "内容", "練習日", "報告者", "原文の抜粋", "Slackの発言"}
var slackTS = regexp.MustCompile(`^[0-9]{10}\.[0-9]{6}$`)
var slackName = regexp.MustCompile(`^[a-zA-Z0-9-]+[.]slack[.]com$`)
var cardNumber = regexp.MustCompile(`[#＃]\s*([0-9０-９]{1,3})`)

func compactText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(norm.NFKC.String(s)), ""))
}
func schoolText(s string) string {
	n := compactText(s)
	n = strings.TrimSuffix(strings.TrimSuffix(n, "大学"), "大")
	if n == "日体" {
		return "日本体育"
	}
	return n
}
func orgText(a recruit.Report) string {
	if a.Team != "" && a.University != "" {
		return a.Team + "・" + a.University
	}
	return a.Team + a.University
}
func reportKey(link, name, org, kind, quote string) string {
	key := link + "\x00" + compactText(name)
	if kind == "名刺配布済み" {
		mark := compactText(quote)
		if m := cardNumber.FindStringSubmatch(quote); m != nil {
			mark = strings.Map(func(r rune) rune {
				if '０' <= r && r <= '９' {
					return r - '０' + '0'
				}
				return r
			}, m[1])
		}
		key += "\x00" + schoolText(org) + "\x00" + mark
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))[:32]
}

type evidence struct {
	id, base, original, parent, when string
}

func linksFor(s recruit.Source, a recruit.Report) (evidence, error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || !slackName.MatchString(u.Host) || u.User != nil || !idPattern.MatchString(s.Channel) || !idPattern.MatchString(s.User) || !slackTS.MatchString(s.TS) || s.ThreadTS != "" && !slackTS.MatchString(s.ThreadTS) || strings.TrimSpace(a.Quote) == "" || strings.TrimSpace(a.Kind) == "" {
		return evidence{}, recruit.ErrInvalid
	}
	base := "https://" + u.Host + "/archives/" + s.Channel + "/p"
	link := base + strings.ReplaceAll(s.TS, ".", "")
	if u.EscapedPath() != strings.TrimPrefix(link, "https://"+u.Host) {
		return evidence{}, recruit.ErrInvalid
	}
	seconds, _ := strconv.ParseInt(s.TS[:10], 10, 64)
	e := evidence{base: link, original: link, when: time.Unix(seconds, 0).In(time.FixedZone("JST", 9*3600)).Format("2006/01/02 15:04"), id: reportKey(link, a.Name, orgText(a), a.Kind, a.Quote)}
	if s.ThreadTS != "" && s.ThreadTS != s.TS {
		e.original += "?thread_ts=" + s.ThreadTS + "&cid=" + s.Channel
		e.parent = base + strings.ReplaceAll(s.ThreadTS, ".", "")
	}
	return e, nil
}

func normalizeURL(s string) string { a, _, _ := strings.Cut(s, "?"); return a }
func cellLinks(c *api.CellData) []string {
	var out []string
	for _, run := range c.TextFormatRuns {
		if run != nil && run.Format != nil && run.Format.Link != nil && run.Format.Link.Uri != "" {
			out = append(out, run.Format.Link.Uri)
		}
	}
	if len(out) > 0 {
		return out
	}
	if c.Hyperlink != "" {
		return []string{c.Hyperlink}
	}
	if f := c.UserEnteredFormat; f != nil && f.TextFormat != nil && f.TextFormat.Link != nil {
		return []string{f.TextFormat.Link.Uri}
	}
	return nil
}
func utf16Len(s string) int64 { return int64(len(utf16.Encode([]rune(s)))) }
func addLink(c *api.CellData, label, link string) {
	text := *c.UserEnteredValue.StringValue
	c.TextFormatRuns = append(c.TextFormatRuns, &api.TextFormatRun{StartIndex: utf16Len(text), Format: &api.TextFormat{Link: &api.Link{Uri: link}, Underline: true}})
	*c.UserEnteredValue.StringValue = text + label
}
func addPlain(c *api.CellData, plain string) {
	text := *c.UserEnteredValue.StringValue
	c.TextFormatRuns = append(c.TextFormatRuns, &api.TextFormatRun{StartIndex: utf16Len(text), Format: &api.TextFormat{}})
	*c.UserEnteredValue.StringValue = text + plain
}
func blankText() *api.CellData {
	s := ""
	return &api.CellData{UserEnteredValue: &api.ExtendedValue{StringValue: &s}}
}
func (e evidence) historyCells(a recruit.Report, reporter, selected string) []*api.CellData {
	practice := a.Practice
	if a.Kind == "日程調整中" && practice != "" {
		practice += "（候補）"
	}
	c := blankText()
	addLink(c, "元の発言", e.original)
	if e.parent != "" {
		addPlain(c, "　")
		addLink(c, "親投稿", e.parent)
	}
	c.Note = updateMarker("", e, selected)
	return []*api.CellData{textCell(e.when), textCell(a.Name), textCell(orgText(a)), textCell(a.Inviter), textCell(a.Kind), textCell(practice), textCell(reporter), textCell(a.Quote), c}
}

// A parent URL cited by a reply does not mean the parent report was logged.
func hasOriginalNote(notes, base string) bool {
	for _, line := range strings.Split(notes, "\n") {
		head, _, _ := strings.Cut(line, "親投稿 ")
		if strings.Contains(head, base) {
			return true
		}
	}
	return false
}

func (e evidence) notes(c *api.CellData, prior string, s recruit.Source, a recruit.Report) (*api.CellData, error) {
	if c.UserEnteredValue != nil && c.UserEnteredValue.StringValue == nil || len(c.ChipRuns) > 0 {
		return nil, recruit.ErrConflict
	}
	dst := blankText()
	*dst.UserEnteredValue.StringValue = prior
	dst.TextFormatRuns = append(dst.TextFormatRuns, c.TextFormatRuns...)
	if prior != "" && len(dst.TextFormatRuns) == 0 && len(cellLinks(c)) > 0 {
		dst.TextFormatRuns = append(dst.TextFormatRuns, &api.TextFormatRun{Format: &api.TextFormat{Link: &api.Link{Uri: cellLinks(c)[0]}}})
	}
	parts := []string{e.when + " Slack（" + s.User + "）", a.Kind}
	if a.Number != "" {
		parts = append(parts, strings.TrimSpace(a.University+" #"+a.Number+" "+a.Position))
	}
	if a.Inviter != "" {
		parts = append(parts, "紹介・声かけ "+a.Inviter)
	}
	if a.Practice != "" {
		parts = append(parts, "練習日 "+a.Practice)
	}
	prefix := strings.Join(parts, " ｜ ") + " ｜ 元の発言 "
	if prior != "" {
		prefix = "\n" + prefix
	}
	addPlain(dst, prefix)
	addLink(dst, e.original, e.original)
	if e.parent != "" {
		addPlain(dst, " ｜ 親投稿 ")
		addLink(dst, e.parent, e.parent)
	}
	if utf16Len(*dst.UserEnteredValue.StringValue) > 50000 {
		return nil, recruit.ErrInvalid
	}
	return dst, nil
}

func completeReport(s recruit.Source, a recruit.Report) bool {
	n := compactText(a.Name)
	if !a.Full || n == "" || n == unknownPlayer || utf8.RuneCountInString(n) < 3 && len(strings.Fields(a.Name)) != 2 || !strings.Contains(compactText(s.Text), n) {
		return false
	}
	if a.Family != "" && a.Given != "" {
		return compactText(a.Family+a.Given) == n || compactText(a.Given+a.Family) == n
	}
	return len(strings.Fields(a.Name)) == 2 || a.Batch && utf8.RuneCountInString(n) >= 4
}
func candidatesFor(players []recruit.Profile, a recruit.Report) ([]recruit.Profile, bool) {
	n := compactText(a.Name)
	if n == "" || n == unknownPlayer || !a.Full && (a.Kind == "名刺配布済み" || a.Batch) {
		return nil, false
	}
	var exact, partial []recruit.Profile
	for _, candidate := range players {
		x := compactText(candidate.Name)
		if x == n {
			exact = append(exact, candidate)
		} else if !a.Full && utf8.RuneCountInString(n) >= 2 && strings.HasPrefix(x, n) {
			partial = append(partial, candidate)
		}
	}
	pool := exact
	if len(pool) == 0 {
		pool = partial
	}
	var compatible []recruit.Profile
	for _, p := range pool {
		if a.University != "" && p.University != "" && schoolText(a.University) != schoolText(p.University) {
			continue
		}
		if a.Team != "" && p.Team != "" && compactText(a.Team) != compactText(p.Team) {
			continue
		}
		compatible = append(compatible, p)
	}
	if len(compatible) != 1 {
		return compatible, false
	}
	p := compatible[0]
	return compatible, len(exact) > 0 || a.University != "" && p.University != "" || a.Team != "" && p.Team != ""
}
