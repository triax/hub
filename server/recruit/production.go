package recruit

import "time"

type Profile = Player

// Report is a single player's evidence from one incoming post.
type Report struct {
	Name, Family, Given, University, Team, Position, Inviter, Practice, Kind, Quote, Number string
	Full, Batch                                                                             bool
}

type RecordResult struct {
	Profile    Profile
	Candidates []Profile
	Added      bool
	ActivityID string
}

type Review struct {
	ID         string
	Source     Source
	Report     Report
	Candidates []Profile
	MessageTS  string
}

type Daily struct {
	New, Practice, Cards, Pending, Activities int
	From, Until                               time.Time
}
