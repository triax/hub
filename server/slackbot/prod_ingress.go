package slackbot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/triax/hub/server/recruit"
)

// The Hub receiver can enqueue jobs but never opens the production spreadsheet.
const prodWorkerURI = "/tasks/recruit/ingest"
const productionService = "recruit"

var prodTS = regexp.MustCompile(`^[0-9]{10}\.[0-9]{6}$`)
var prodChannel = regexp.MustCompile(`^[CG][A-Z0-9]+$`)
var prodTeam = regexp.MustCompile(`^T[A-Z0-9]+$`)

type prodJob struct {
	Team, Channel, User, TS, Thread, Text string
	ReviewID, Choice, MessageTS           string
	Daily                                 string `json:",omitempty"` // JST date ending the reporting window at 09:00
}
type prodIngress struct {
	team, channel, secret string
	queue                 TaskEnqueuer
}

func prodKey(s ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(s, "\x00"))))[:40]
}
func newProdIngress(get func(string) string) (*prodIngress, error) {
	p := &prodIngress{team: get("RECRUIT_TEAM_ID"), channel: get("RECRUIT_REVIEW_CHANNEL"), secret: get("SLACK_SIGNING_SECRET")}
	q := CloudTasksEnqueuer{Project: get("GOOGLE_CLOUD_PROJECT"), Location: get("CLOUD_TASKS_LOCATION"), Queue: get("RECRUIT_QUEUE"), Service: productionService}
	if get("GAE_APPLICATION") == "" || get("GAE_SERVICE") != "default" || !prodTeam.MatchString(p.team) || !prodChannel.MatchString(p.channel) || strings.TrimSpace(p.secret) == "" || q.Project == "" || q.Location == "" || q.Queue == "" || q.Queue == DefaultCloudTasksQueue {
		return nil, recruit.ErrInvalid
	}
	p.queue = q
	return p, nil
}
func (p *prodIngress) verify(req *http.Request) bool {
	return p != nil && (&RecruitBridge{secret: p.secret}).verify(req)
}
func (p *prodIngress) queueJob(w http.ResponseWriter, r *http.Request, j prodJob) {
	if j.Team != p.team || j.Channel != p.channel || !recruitUserID.MatchString(j.User) || j.User == "USLACKBOT" || j.Daily != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	id := prodKey(j.Team, j.Channel, j.TS, j.ReviewID, j.MessageTS, j.User, j.Choice)
	p.enqueue(w, r, "recruit-"+id, j)
}

// RecruitDaily runs on the default App Engine service. It never opens the ledger
// or sends a summary itself: reports, answers and summaries all share one queue.
func (bot *Bot) RecruitDaily(w http.ResponseWriter, r *http.Request) {
	bot.production.queueDaily(w, r, time.Now())
}

func (p *prodIngress) queueDaily(w http.ResponseWriter, r *http.Request, now time.Time) {
	if p == nil || r.Method != http.MethodGet || r.URL.Path != "/tasks/recruit/daily" ||
		r.Header.Get("X-AppEngine-Cron") != "true" || r.Header.Get("X-AppEngine-QueueName") != "" {
		http.NotFound(w, r)
		return
	}
	local := now.In(prodJST)
	if local.Hour() < 9 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	j := prodJob{Team: p.team, Channel: p.channel, Daily: local.Format(time.DateOnly)}
	p.enqueue(w, r, j.dailyTaskName(), j)
}

func (j prodJob) dailyTaskName() string {
	return "recruit-daily-" + prodKey(j.Team, j.Channel, j.Daily)
}

func (p *prodIngress) enqueue(w http.ResponseWriter, r *http.Request, name string, j prodJob) {
	body, err := json.Marshal(j)
	if err != nil || len(body) > 300000 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2400*time.Millisecond)
	defer cancel()
	if err = p.queue.Enqueue(ctx, name, prodWorkerURI, body); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}
func (p *prodIngress) receive(w http.ResponseWriter, r *http.Request, e Payload, signed bool) {
	if !signed {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	field := func(key string) string { s, _ := e.Event[key].(string); return s }
	j := prodJob{Team: e.TeamID, Channel: field("channel"), User: field("user"), TS: field("ts"), Thread: field("thread_ts"), Text: strings.TrimSpace(field("text"))}
	if e.Type != slackevents.CallbackEvent || e.IsExtSharedChannel || field("type") != "message" || field("channel_type") != "group" ||
		field("bot_id") != "" || field("app_id") != "" || field("workflow_id") != "" || e.Event["bot_profile"] != nil || e.Event["edited"] != nil ||
		!prodTS.MatchString(j.TS) || j.Thread != "" && (!prodTS.MatchString(j.Thread) || j.Thread > j.TS) || j.Text == "" || j.User == "" || j.User == "USLACKBOT" {
		w.WriteHeader(http.StatusOK)
		return
	}
	switch field("subtype") {
	case "", "thread_broadcast", "file_share":
	default:
		w.WriteHeader(http.StatusOK)
		return
	}
	// Drop obvious non-reports before the queue; no DM, no profile or token in the task.
	if prodNone.MatchString(strings.TrimSpace(j.Text)) || prodNoise.MatchString(j.Text) && !prodSignal.MatchString(j.Text) && j.Thread == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	p.queueJob(w, r, j)
}
func prodAction(c slack.InteractionCallback) bool {
	for _, a := range c.ActionCallback.BlockActions {
		if a != nil && (strings.HasPrefix(a.ActionID, prodReviewPrefix) || strings.HasPrefix(a.BlockID, prodReviewPrefix)) {
			return true
		}
	}
	return false
}
func (p *prodIngress) click(w http.ResponseWriter, r *http.Request, c slack.InteractionCallback, signed bool) {
	if p == nil || !signed || len(r.PostForm["payload"]) != 1 || r.PostForm.Get("payload") != r.Form.Get("payload") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	id, v, ok := productionChoice(c)
	if !ok || !prodTS.MatchString(c.Container.MessageTs) || c.Container.ChannelID != "" && c.Container.ChannelID != c.Channel.ID {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	p.queueJob(w, r, prodJob{Team: c.Team.ID, Channel: c.Channel.ID, User: c.User.ID, ReviewID: id, Choice: v, MessageTS: c.Container.MessageTs})
}
