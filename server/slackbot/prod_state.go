package slackbot

import (
	"time"

	"github.com/triax/hub/server/recruit"
)

type prodCount struct {
	When                int64
	Person              string
	New, Practice, Card bool
}
type prodContext struct {
	ID, Name, University, Team, Latest string
	Mixed                              bool
	Seen                               int64
}
type pendingReview struct {
	Q        recruit.Review
	Created  int64
	Activity string
	Choice   string
}
type prodState struct {
	Done      map[string]int64
	Threads   map[string]prodContext
	Pending   map[string]pendingReview
	Counts    map[string]prodCount
	Delivered string
}

func (s *prodState) prepare(now time.Time) {
	if s.Done == nil {
		s.Done = map[string]int64{}
	}
	if s.Threads == nil {
		s.Threads = map[string]prodContext{}
	}
	if s.Pending == nil {
		s.Pending = map[string]pendingReview{}
	}
	if s.Counts == nil {
		s.Counts = map[string]prodCount{}
	}
	for k, v := range s.Done {
		if v < now.AddDate(0, 0, -8).Unix() {
			delete(s.Done, k)
		}
	}
	for k, v := range s.Threads {
		if v.Seen < now.AddDate(0, 0, -30).Unix() {
			delete(s.Threads, k)
		}
	}
	for k, v := range s.Pending {
		if v.Created < now.AddDate(0, 0, -14).Unix() {
			delete(s.Pending, k)
		}
	}
	for k, v := range s.Counts {
		if v.When < now.AddDate(0, 0, -3).Unix() {
			delete(s.Counts, k)
		}
	}
}

var prodJST = time.FixedZone("JST", 9*60*60)

func (s *prodState) digest(until time.Time) recruit.Daily {
	d := recruit.Daily{Until: until, From: until.Add(-24 * time.Hour), Pending: len(s.Pending)}
	added, practice, cards := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, v := range s.Counts {
		if v.When < d.From.Unix() || v.When >= d.Until.Unix() {
			continue
		}
		d.Activities++
		if v.New {
			added[v.Person] = true
		}
		if v.Practice {
			practice[v.Person] = true
		}
		if v.Card {
			cards[v.Person] = true
		}
	}
	d.New = len(added)
	d.Practice = len(practice)
	d.Cards = len(cards)
	return d
}
