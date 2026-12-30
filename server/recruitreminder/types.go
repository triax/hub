// Package recruitreminder builds outbound reminders from the human-maintained ledger.
package recruitreminder

import "time"

var JST = time.FixedZone("JST", 9*60*60)

type Kind string

const (
	Week    Kind = "week"
	Meal    Kind = "meal"
	Eve     Kind = "eve"
	Follow  Kind = "follow"
	Summary Kind = "summary"
)

type Person struct {
	ID, Name, Position, Status, Action, Note string
	Owners                                   []string
	Date                                     time.Time
}

type Ledger struct {
	People  []Person
	Members map[string]string
	GID     int64
}

type Plan struct {
	Kind      Kind
	Day       time.Time
	List      []Person
	Groups    [4][]Person
	Counts    [5]int
	WeekTotal int
}

type Targets struct {
	Leads   [2]string
	Members map[string]string
	URL     string
}

type Post struct {
	Text  string
	Reply bool
}
