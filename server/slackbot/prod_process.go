package slackbot

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/triax/hub/server/recruit"
)

type prodLedger interface {
	SaveBatch(context.Context, recruit.Source, []recruit.Report) ([]recruit.RecordResult, error)
	Save(context.Context, recruit.Source, recruit.Report, string) (recruit.RecordResult, error)
	ApproveJoin(context.Context, recruit.Profile) error
}

type prodMessenger interface {
	Allowed(context.Context, string) (bool, error)
	Permalink(context.Context, string) (string, error)
	Ask(context.Context, recruit.Review) (string, error)
	Close(context.Context, string, string) error
	Summary(context.Context, recruit.Daily) error
}
type prodRun struct {
	team, channel string
	chat          prodMessenger
	book          prodLedger
	extract       func(context.Context, string, string) ([]recruit.Report, error)
}

func threadOf(s recruit.Source) string {
	if s.ThreadTS != "" {
		return s.ThreadTS
	}
	return s.TS
}
func prodContextFor(p recruit.Profile, ts string, now int64) prodContext {
	return prodContext{ID: p.ID, Name: p.Name, University: p.University, Team: p.Team, Latest: ts, Seen: now}
}

// Only accept a reply naming one candidate (or an unambiguous school) for
// the one active question in this thread. Never interpret an ACK as a choice.
func matchReply(q recruit.Review, text string) string {
	t := prodCompact(text)
	t = strings.TrimRight(t, "!。")
	for _, ending := range []string{"の方です", "のほうです", "の方", "のほう", "です", "だよ", "さん"} {
		t = strings.TrimSuffix(t, ending)
	}
	if t == "" {
		return ""
	}
	id := ""
	for _, p := range q.Candidates {
		org := strings.TrimSuffix(prodCompact(p.University), "学")
		if t == prodCompact(p.Name) || t == prodCompact(p.University) || t == org || t == prodCompact(p.Team) {
			if id != "" {
				return ""
			}
			id = p.ID
		}
	}
	return id
}
func (w prodRun) process(ctx context.Context, state *prodState, j prodJob, now time.Time, save func() error) error {
	if j.Channel != w.channel || j.Team != w.team || !recruitUserID.MatchString(j.User) || j.User == "USLACKBOT" {
		return recruit.ErrDenied
	}
	if j.ReviewID != "" {
		return w.resolve(ctx, state, j, now, save)
	}
	if !prodTS.MatchString(j.TS) || j.Thread != "" && (!prodTS.MatchString(j.Thread) || j.Thread > j.TS) || j.Text == "" {
		return recruit.ErrInvalid
	}
	if _, ok := state.Done[j.TS]; ok {
		return nil
	}
	// A durable question means this exact post was written already.
	// Do not ask the model to reinterpret it after Slack timed out.
	for _, pending := range state.Pending {
		if pending.Q.Source.TS == j.TS {
			return w.flushQuestions(ctx, state, j.TS, now, save)
		}
	}
	source := recruit.Source{Channel: j.Channel, Team: j.Team, User: j.User, TS: j.TS, Text: j.Text, ThreadTS: j.Thread}
	root := threadOf(source)
	var parent string
	if root != j.TS {
		var matches []pendingReview
		for _, q := range state.Pending {
			if threadOf(q.Q.Source) == root && q.Q.MessageTS != "" && q.Q.MessageTS < j.TS {
				matches = append(matches, q)
			}
		}
		if len(matches) == 1 {
			q := matches[0].Q
			if id := matchReply(q, j.Text); id != "" {
				j.ReviewID = q.ID
				j.MessageTS = q.MessageTS
				j.Choice = id
				if err := w.resolve(ctx, state, j, now, save); err != nil {
					return err
				}
				state.Done[j.TS] = now.Unix()
				return nil
			}
		}
		if prev := state.Threads[root]; !prev.Mixed && prev.Name != "" && prev.Latest < j.TS {
			parent = prev.Name
		}
	}
	// Only a minimal reference is sent to the extractor. No ledger or full thread.
	reports, err := w.extract(ctx, j.Text, parent)
	if err != nil {
		return err
	}
	if len(reports) == 0 {
		return nil
	}
	source.URL, err = w.chat.Permalink(ctx, j.TS)
	if err != nil {
		return err
	}
	if !recruitLink(source) {
		return recruit.ErrInvalid
	}
	source.Parent = parent
	for i := range reports {
		if reports[i].Inviter == "投稿者" {
			reports[i].Inviter = source.User
		}
		if len(reports) > 1 {
			reports[i].Batch = true
		}
		if prev := state.Threads[root]; parent != "" && prodCompact(reports[i].Name) == prodCompact(parent) {
			if reports[i].Team == "" {
				reports[i].Team = prev.Team
			}
			if reports[i].University == "" {
				reports[i].University = prev.University
			}
		}
	}
	results, err := w.book.SaveBatch(ctx, source, reports)
	if err != nil {
		return err
	}
	if len(results) != len(reports) {
		return recruit.ErrInvalid
	}
	posted, _ := strconv.ParseInt(j.TS[:10], 10, 64)
	for i, res := range results {
		a := reports[i]
		if res.ActivityID == "" {
			return recruit.ErrInvalid
		}
		if _, ok := state.Counts[res.ActivityID]; !ok {
			who := res.Profile.ID
			if who == "" {
				who = res.ActivityID
			}
			state.Counts[res.ActivityID] = prodCount{When: posted, Person: prodKey(who), New: res.Added, Practice: a.Kind == "練習参加予定", Card: a.Kind == "名刺配布済み"}
		}
		if err = w.join(ctx, res.Profile, a); err != nil {
			return err
		}
		if len(res.Candidates) == 0 || a.Batch && !a.Full {
			continue
		}
		// Persist only what is needed for a later identity decision.
		id := prodKey(w.channel, res.ActivityID)
		if _, ok := state.Pending[id]; ok {
			continue
		}
		q := recruit.Review{ID: id, Report: a, Source: source}
		q.Source.Text = a.Quote
		for _, c := range res.Candidates {
			q.Candidates = append(q.Candidates, recruit.Player{ID: c.ID, Name: c.Name, Team: c.Team, University: c.University})
		}
		state.Pending[id] = pendingReview{Q: q, Created: now.Unix(), Activity: res.ActivityID}
	}
	// Keep a single-person context only while *every* recorded item points
	// at that person. This is deliberately sticky, including late arrivals.
	prev, known := state.Threads[root]
	var profile recruit.Profile
	if len(results) == 1 {
		profile = results[0].Profile
	}
	next := prodContextFor(profile, j.TS, now.Unix())
	if prev.Latest > next.Latest {
		next.Latest = prev.Latest
	}
	if prev.Mixed || len(results) > 1 || (known && (prev.ID == "" || prev.ID != profile.ID)) || (!known && j.TS != root) {
		next = prodContext{Mixed: true, Latest: next.Latest, Seen: now.Unix()}
	}
	state.Threads[root] = next
	if err = save(); err != nil {
		return err
	}
	return w.flushQuestions(ctx, state, j.TS, now, save)
}
func (w prodRun) flushQuestions(ctx context.Context, state *prodState, sourceTS string, now time.Time, save func() error) error {
	for id, p := range state.Pending {
		if p.Q.Source.TS != sourceTS || p.Q.MessageTS != "" {
			continue
		}
		ts, e := w.chat.Ask(ctx, p.Q)
		if e != nil {
			return e
		}
		p.Q.MessageTS = ts
		state.Pending[id] = p
		if err := save(); err != nil {
			return err
		}
	}
	state.Done[sourceTS] = now.Unix()
	return nil
}
func (w prodRun) join(ctx context.Context, p recruit.Profile, a recruit.Report) error {
	if p.ID == "" || p.Progress == "入部済み" || a.Kind != "入部の報告" || !confirmedRecruitJoin(a.Quote) {
		return nil
	}
	// Never retry a stale approval on top of a manual edit.
	if err := w.book.ApproveJoin(ctx, p); !errors.Is(err, recruit.ErrConflict) {
		return err
	}
	return nil
}
func (w prodRun) resolve(ctx context.Context, state *prodState, j prodJob, now time.Time, save func() error) error {
	p, ok := state.Pending[j.ReviewID]
	if !ok {
		return nil
	}
	q := p.Q
	if q.Source.Channel != w.channel || q.Source.Team != w.team || q.MessageTS == "" || j.MessageTS != q.MessageTS {
		return recruit.ErrDenied
	}
	valid := j.Choice == "skip"
	for _, cand := range q.Candidates {
		if cand.ID == j.Choice {
			valid = true
		}
	}
	if !valid {
		return recruit.ErrDenied
	}
	ok, err := w.chat.Allowed(ctx, j.User)
	if err != nil {
		return err
	}
	if !ok {
		return recruit.ErrDenied
	}
	if p.Choice != "" && p.Choice != j.Choice {
		return nil
	}
	p.Choice = j.Choice
	state.Pending[q.ID] = p
	if err = save(); err != nil {
		return err
	}
	msg := "確認終了。活動履歴のみ残しました。"
	if j.Choice != "skip" {
		res, err := w.book.Save(ctx, q.Source, q.Report, j.Choice)
		if errors.Is(err, recruit.ErrConflict) {
			// An optimistic conflict is not a transient write error. The
			// ledger's immutable activity marker protects an existing link.
			// Release the selection so other candidates and skip still work.
			p.Choice = ""
			state.Pending[q.ID] = p
			return save()
		}
		if err != nil {
			return err
		}
		if res.Profile.ID != j.Choice {
			return recruit.ErrConflict
		}
		if err = w.join(ctx, res.Profile, q.Report); err != nil {
			return err
		}
		root := threadOf(q.Source)
		if !state.Threads[root].Mixed && state.Threads[root].Latest <= q.Source.TS && !q.Report.Batch {
			state.Threads[root] = prodContextFor(res.Profile, q.Source.TS, now.Unix())
		}
		if v, ok := state.Counts[p.Activity]; ok {
			v.Person = prodKey(res.Profile.ID)
			state.Counts[p.Activity] = v
		}
		msg = "確認済み。指定の選手に紐づけました。"
	}
	if err = w.chat.Close(ctx, q.MessageTS, msg); err != nil {
		return err
	}
	delete(state.Pending, q.ID)
	return nil
}
func (w prodRun) daily(ctx context.Context, s *prodState, now time.Time, save func() error) error {
	local := now.In(prodJST)
	until := time.Date(local.Year(), local.Month(), local.Day(), 9, 0, 0, 0, prodJST)
	if local.Before(until) {
		return nil
	}
	key := until.Format("2006-01-02")
	if s.Delivered >= key {
		return nil
	}
	if err := w.chat.Summary(ctx, s.digest(until)); err != nil {
		return err
	}
	s.Delivered = key
	return save()
}
