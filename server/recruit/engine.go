package recruit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Engine is a single-process pilot. Only the adapter can enable real side
// effects. In-flight approvals expire on restart and are never accepted by ID alone.
type Engine struct {
	mu      sync.Mutex
	ledger  Ledger
	ai      Extractor
	lead    string
	owners  map[string]string
	now     func() time.Time
	pending map[string]pending
	seen    map[string]time.Time
}
type pending struct {
	Request
	until time.Time
}

const lifetime = 7 * 24 * time.Hour

func NewEngine(ledger Ledger, ai Extractor, lead string, owners map[string]string) *Engine {
	return &Engine{ledger: ledger, ai: ai, lead: lead, owners: owners, now: time.Now, pending: map[string]pending{}, seen: map[string]time.Time{}}
}

func (e *Engine) prune() {
	now := e.now()
	for k, v := range e.pending {
		if !now.Before(v.until) {
			delete(e.pending, k)
		}
	}
	for k, t := range e.seen {
		if !now.Before(t) {
			delete(e.seen, k)
		}
	}
}
func (e *Engine) Pending(id string) (Request, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prune()
	p, ok := e.pending[id]
	r := p.Request
	r.Options = slices.Clone(r.Options)
	return r, ok
}

func newID() string {
	var b [12]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func norm(v string) string { return strings.ToLower(strings.Join(strings.Fields(v), "")) }
func school(v string) string {
	v = norm(v)
	if strings.HasSuffix(v, "大学") {
		return strings.TrimSuffix(v, "学")
	}
	return v
}
func sameSchool(a, b string) bool {
	return school(a) == school(b)
}
func currentActor(p Player, e *Engine) string {
	if uid := e.owners[p.Owner]; p.Owner != "" && uid != "" {
		return uid
	}
	return e.lead
}
func (r *Result) log(s string) { r.History = append(r.History, s) }
func (e *Engine) ask(out *Result, q Request) {
	if q.Actor == "" {
		q.Actor = e.lead
	}
	q.ID = newID()
	if q.Options == nil && q.Field != Clarify {
		q.Options = []Option{{"承認", "approve"}}
	}
	q.Options = append(q.Options, Option{"変更しない", "skip"})
	// Store only the identity and preconditions needed for this review.
	q.Player.Notes = ""
	q.Options = slices.Clone(q.Options)
	out.Requests = append(out.Requests, q)
}

func (e *Engine) publish(r Result) {
	for _, q := range r.Requests {
		q.Options = slices.Clone(q.Options)
		e.pending[q.ID] = pending{q, e.now().Add(lifetime)}
	}
}

func validSource(s Source) bool {
	if s.User == "" || s.Team == "" || s.Channel == "" || strings.TrimSpace(s.Text) == "" {
		return false
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.HasSuffix(u.Hostname(), ".slack.com") || u.Port() != "" {
		return false
	}
	sec, frac, ok := strings.Cut(s.TS, ".")
	if !ok || len(sec) != 10 || len(frac) != 6 {
		return false
	}
	if _, err := strconv.ParseUint(sec+frac, 10, 64); err != nil {
		return false
	}
	return u.Path == "/archives/"+s.Channel+"/p"+sec+frac
}

func (e *Engine) Receive(ctx context.Context, s Source) (Result, error) {
	var r Result
	if !validSource(s) || e.lead == "" || e.ai == nil || e.ledger == nil {
		return r, ErrInvalid
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prune()
	key := s.Team + "/" + s.Channel + "/" + s.TS
	if _, done := e.seen[key]; done {
		r.log("同じ発言は処理済みです")
		return r, nil
	}
	facts, err := e.ai.ExtractRecruit(ctx, s)
	if err != nil {
		return r, err
	}
	if err = e.handle(ctx, s, facts, &r); err != nil {
		return Result{}, err
	}
	e.publish(r)
	e.seen[key] = e.now().Add(lifetime)
	return r, nil
}

func validFact(f Fact) bool {
	switch f.Contact {
	case "", "インスタ公式", "メール（HP問い合わせ）", "LINE", "未コンタクト":
	default:
		return false
	}
	switch f.Progress {
	case "", "未コンタクト", "返信待ち", "要返信", "練習参加予定", "練習参加済み", "入部済み":
	default:
		return false
	}
	return (f.Category == "" || f.Category == "学生" || f.Category == "社会人") && !strings.ContainsAny(f.Owner, "\r\n<>") && !strings.HasPrefix(f.Owner, "=")
}

func (e *Engine) handle(ctx context.Context, s Source, facts []Fact, out *Result) error {
	if len(facts) == 0 {
		out.log("リクルートの報告はありません。台帳はそのままです")
		return nil
	}
	for _, f := range facts {
		if !validFact(f) || !f.Invitation.valid(f) || strings.TrimSpace(f.Quote) == "" || !strings.Contains(s.Text, f.Quote) {
			return ErrInvalid
		}
	}
	rows, err := e.ledger.List(ctx)
	if err != nil {
		return err
	}
	for _, f := range facts {
		q := Request{Source: s, Fact: f}
		if f.Question != "" || norm(f.Name) == "" {
			q.Field = Clarify
			q.Title = f.Question
			if q.Title == "" {
				q.Title = "どの選手の報告か、氏名と所属を教えてください"
			}
			e.ask(out, q)
			continue
		}
		exact, names := match(rows, f)
		switch {
		case len(exact) == 1 && canRecordWithoutQuestion(exact[0], f):
			if err := e.record(ctx, s, f, exact[0], out); err != nil {
				return err
			}
		case len(exact) > 0 && len(exact) <= 5:
			q.Field = Identity
			q.Title = f.Name + "さんはどの選手ですか？"
			for _, p := range exact {
				affiliation := p.University
				if p.Team != "" {
					affiliation = p.Team
				}
				q.Options = append(q.Options, Option{strings.TrimSpace(p.Name+" "+affiliation) + " (" + p.ID + ")", "pick:" + p.ID})
			}
			e.ask(out, q)
		case len(names) == 0 && f.FullName && f.New && ((f.Category == "学生" && f.University != "") || (f.Category == "社会人" && f.Team != "")):
			q.Field = Registration
			q.Title = f.Name + "さんを新規登録しますか？"
			q.After = strings.TrimSpace(f.Category + " " + f.Team + " " + f.University)
			e.ask(out, q)
		default:
			q.Field = Clarify
			q.Title = f.Name + "さんの氏名・所属と、名簿に登録済みかどうかを教えてください"
			if f.Invitation.Kind != "" && len(names) == 0 && f.FullName {
				switch f.Category {
				case "":
					q.Title = f.Name + "さんは学生ですか、社会人ですか？ 在学中の大学か所属チームも分かれば教えてください"
				case "学生":
					q.Title = f.Name + "さんの大学名を教えてください"
				case "社会人":
					q.Title = f.Name + "さんの所属チームを教えてください"
				}
			}
			e.ask(out, q)
		}
	}
	if len(out.Requests) > 0 {
		out.log(fmt.Sprintf("Slackでの確認が%d件あります", len(out.Requests)))
	}
	return nil
}

// A prefix suggests a candidate for a human to pick, not necessarily a surname.
// For example, a report about 山田 may refer to someone other than 山田原.
func canRecordWithoutQuestion(p Player, f Fact) bool {
	if f.FullName {
		return norm(p.Name) == norm(f.Name)
	}
	parts := strings.Fields(p.Name)
	return len(parts) >= 2 && norm(parts[0]) == norm(f.Name) && (f.University != "" || f.Team != "")
}

// No fuzzy name match can silently attach evidence to an unrelated player.
func match(rows []Player, f Fact) (aligned, named []Player) {
	for _, p := range rows {
		if norm(p.Name) != norm(f.Name) && (f.FullName || !strings.HasPrefix(norm(p.Name), norm(f.Name))) {
			continue
		}
		named = append(named, p)
		if (f.Category != "" && p.Category != f.Category) || (f.University != "" && !sameSchool(f.University, p.University)) || (f.Team != "" && norm(f.Team) != norm(p.Team)) {
			continue
		}
		aligned = append(aligned, p)
	}
	return
}

func note(s Source, f Fact) string {
	sec, _, _ := strings.Cut(s.TS, ".")
	t, _ := strconv.ParseInt(sec, 10, 64)
	when := time.Unix(t, 0).In(time.FixedZone("JST", 9*3600)).Format("2006/01/02 15:04")
	summary := f.Summary
	if summary == "" || !strings.Contains(f.Quote, summary) {
		summary = f.Quote
	}
	summary = strings.Join(strings.Fields(summary), " ")
	contact := ""
	if f.Current && f.Contact != "" {
		contact = " ｜ " + f.Contact
	}
	channel := s.Channel
	if s.ChannelName != "" {
		channel = "#" + s.ChannelName
	}
	if f.Invitation.Kind != "" {
		return f.Invitation.line(s, f, when, channel)
	}
	if s.ClarificationURL != "" {
		summary += " （確認の返信 " + s.ClarificationURL + "）"
	}
	return when + " ｜ Slack " + channel + " / " + s.User + contact + " ｜ " + summary + " ｜ " + s.URL
}

func (e *Engine) record(ctx context.Context, s Source, f Fact, p Player, out *Result) error {
	if loggedSource(p.Notes, s.URL) {
		out.log("元の発言はすでに記録されています")
	} else {
		// Only replace an explicitly robot-recorded medium with a newer report.
		// A manual value whose date is unknown takes priority over speculation.
		if f.Current && f.Contact != "" && f.Contact != p.Contact {
			if canSetMedium(p, s, f.Contact) {
				if err := e.ledger.Change(ctx, p.ID, Contact, p.Contact, f.Contact); err != nil {
					return err
				}
				out.log("連絡手段を「" + f.Contact + "」に更新しました")
			} else {
				out.log("記入済みの連絡手段を優先しました")
			}
		}
		line := note(s, f)
		if p.Notes != "" {
			line = p.Notes + "\n" + line
		}
		if err := e.ledger.Change(ctx, p.ID, Notes, p.Notes, line); err != nil {
			return err
		}
		out.log("備考に日時・報告内容・元発言のリンクを追記しました")
	}
	if f.Progress != "" && p.Progress != f.Progress {
		e.ask(out, Request{Field: Progress, Player: p, Source: s, Fact: f, Title: p.Name + "さんの進捗", Actor: currentActor(p, e), Before: p.Progress, After: f.Progress})
	}
	if f.Owner != "" && norm(p.Owner) != norm(f.Owner) {
		e.ask(out, Request{Field: Owner, Player: p, Source: s, Fact: f, Title: p.Name + "さんの主担当", Before: p.Owner, After: f.Owner})
	}
	if (f.Progress != "" || f.Owner != "") && (f.Progress == "" || f.Progress == p.Progress) && (f.Owner == "" || norm(f.Owner) == norm(p.Owner)) {
		out.log("進捗・主担当は記入済みです")
	}
	return nil
}

func canSetMedium(p Player, s Source, next string) bool {
	if p.Contact == "" {
		return true
	}
	if next == "未コンタクト" {
		return false
	}
	// Derive the time from Slack's exact timestamp in the recorded permalink.
	latest, medium := "", ""
	for _, line := range strings.Split(p.Notes, "\n") {
		parts := strings.Split(line, " ｜ ")
		if len(parts) < 5 || !strings.HasPrefix(parts[1], "Slack ") || !slices.Contains([]string{"未コンタクト", "インスタ公式", "LINE", "メール（HP問い合わせ）"}, parts[2]) {
			continue
		}
		u, err := url.Parse(parts[len(parts)-1])
		if err != nil || !strings.HasSuffix(u.Hostname(), ".slack.com") {
			continue
		}
		_, ts, ok := strings.Cut(u.Path, "/p")
		if !ok || len(ts) != 16 {
			continue
		}
		if _, err := strconv.ParseUint(ts, 10, 64); err != nil {
			continue
		}
		if ts > latest {
			latest, medium = ts, parts[2]
		}
	}
	return latest != "" && medium == p.Contact && strings.ReplaceAll(s.TS, ".", "") > latest
}

func (e *Engine) check(id, actor string) (Request, error) {
	e.prune()
	p, ok := e.pending[id]
	if !ok {
		return Request{}, ErrExpired
	}
	if actor == "" || p.Actor != actor {
		return Request{}, ErrDenied
	}
	return p.Request, nil
}

func (e *Engine) Decide(ctx context.Context, id, actor, value string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var r Result
	q, err := e.check(id, actor)
	if err != nil {
		return r, err
	}
	if !slices.ContainsFunc(q.Options, func(o Option) bool { return value == o.Value }) {
		return r, ErrInvalid
	}
	if value == "skip" {
		delete(e.pending, id)
		r.log("変更せずに確認を終えました")
		return r, nil
	}
	rows, err := e.ledger.List(ctx)
	if err != nil {
		return r, err
	}
	err = e.resolve(ctx, q, value, rows, &r)
	if errors.Is(err, ErrConflict) {
		r.log(ErrConflict.Error())
		err = nil
	}
	if err != nil {
		return Result{}, err
	}
	delete(e.pending, id)
	e.publish(r)
	return r, nil
}

func (e *Engine) resolve(ctx context.Context, q Request, value string, rows []Player, out *Result) error {
	f, s := q.Fact, q.Source
	switch q.Field {
	case Identity:
		matches, _ := match(rows, f)
		for _, p := range matches {
			if "pick:"+p.ID == value {
				return e.record(ctx, s, f, p, out)
			}
		}
		return ErrConflict
	case Registration:
		_, named := match(rows, f)
		if len(named) != 0 {
			return ErrConflict
		}
		prefix := "ST-"
		if f.Category == "社会人" {
			prefix = "AD-"
		}
		p := Player{ID: prefix + q.ID[:14], Name: f.Name, Category: f.Category, University: f.University, Team: f.Team, Notes: note(s, f)}
		if f.Current {
			p.Contact = f.Contact
		}
		if err := e.ledger.Register(ctx, p); err != nil {
			return err
		}
		out.log("名簿と進捗管理台帳に同じ候補IDで登録しました")
		return e.record(ctx, s, f, p, out)
	case Progress, Owner:
		for _, p := range rows {
			if p.ID != q.Player.ID {
				continue
			}
			if p.Name != q.Player.Name || p.Category != q.Player.Category || p.University != q.Player.University || p.Team != q.Player.Team {
				return ErrConflict
			}
			current, field := p.Owner, "主担当"
			if q.Field == Progress {
				current, field = p.Progress, "進捗"
			}
			if current == q.After {
				out.log(field + "はすでに記入済みです")
				return nil
			}
			if current != q.Before {
				return ErrConflict
			}
			if q.Field == Progress && currentActor(p, e) != q.Actor {
				q.Actor = currentActor(p, e)
				q.Player = p
				q.Options = nil
				e.ask(out, q)
				out.log("主担当が変わったため、現在の担当者に確認します")
				return nil
			}
			if err := e.ledger.Change(ctx, p.ID, q.Field, q.Before, q.After); err != nil {
				return err
			}
			out.log(field + "を「" + q.After + "」に更新しました")
			return nil
		}
		return ErrConflict
	}
	return ErrInvalid
}

// A free-text reply only resolves uncertainty. It cannot approve a field.
func (e *Engine) Answer(ctx context.Context, id string, reply Source) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var r Result
	q, err := e.check(id, reply.User)
	if err != nil {
		return r, err
	}
	if q.Field != Clarify || !validSource(reply) || reply.Team != q.Source.Team || len(reply.Text) > 4000 {
		return r, ErrInvalid
	}
	s := q.Source
	s.Clarification = reply.Text
	s.ClarificationURL = reply.URL
	facts, err := e.ai.ExtractRecruit(ctx, s)
	if err != nil {
		return r, err
	}
	if len(facts) != 1 || q.Fact.Name != "" && !strings.HasPrefix(norm(facts[0].Name), norm(q.Fact.Name)) {
		return r, ErrInvalid
	}
	if err = e.handle(ctx, s, facts, &r); err != nil {
		return Result{}, err
	}
	delete(e.pending, id)
	e.publish(r)
	return r, nil
}
