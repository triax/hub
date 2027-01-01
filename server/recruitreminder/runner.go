package recruitreminder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

type config struct {
	Project     string   `json:"project"`
	Spreadsheet string   `json:"spreadsheet"`
	Team        string   `json:"team"`
	Channel     string   `json:"channel"`
	ChannelName string   `json:"channel_name"`
	BotUser     string   `json:"bot_user"`
	Leads       []string `json:"leads"`
}

var errConfig = errors.New("invalid reminder configuration")

func parseConfig(env func(string) string) (config, error) {
	var c config
	d := json.NewDecoder(strings.NewReader(env("RECRUIT_REMINDER_CONFIG_JSON")))
	d.DisallowUnknownFields()
	if (env("HUB_RECRUIT_MODE") != "check" && env("HUB_RECRUIT_MODE") != "live") ||
		d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF ||
		(env("GAE_SERVICE") != "default" && env("GAE_SERVICE") != "dev") || c.Project != env("GOOGLE_CLOUD_PROJECT") ||
		!regexp.MustCompile("^[a-z][a-z0-9-]{4,28}[a-z0-9]$").MatchString(c.Project) ||
		!regexp.MustCompile("^[A-Za-z0-9_-]{20,120}$").MatchString(c.Spreadsheet) ||
		!regexp.MustCompile("^T[A-Z0-9]{8,13}$").MatchString(c.Team) ||
		!regexp.MustCompile("^[a-z0-9_-]{1,80}$").MatchString(c.ChannelName) ||
		!slackChannelPattern.MatchString(c.Channel) || !memberIDPattern.MatchString(c.BotUser) ||
		len(c.Leads) != 2 || c.Leads[0] == c.Leads[1] ||
		strings.TrimSpace(env("SLACK_BOT_USER_OAUTH_TOKEN")) == "" {
		return config{}, errConfig
	}
	for _, id := range c.Leads {
		if !memberIDPattern.MatchString(id) || id == c.BotUser {
			return config{}, errConfig
		}
	}
	return c, nil
}

type worker struct {
	book  string
	leads [2]string
	key   string
	svc   *sheets.Service
	slack Slack
	now   func() time.Time
	// The Monday evening reminder and summary can arrive together.
	sendMu   sync.Mutex
	nextSend time.Time
	interval time.Duration
}

// NewHandler は既存HubのCronルーターからのみ呼び出す。
// There is no interactive endpoint and no caller-supplied destination or date.
func NewHandler(ctx context.Context, env func(string) string) (http.Handler, error) {
	c, err := parseConfig(env)
	if err != nil {
		return nil, err
	}
	checkOnly := env("HUB_RECRUIT_MODE") == "check"
	scope := sheets.SpreadsheetsScope
	if checkOnly {
		scope = sheets.SpreadsheetsReadonlyScope
	}
	svc, err := sheets.NewService(ctx, option.WithScopes(scope))
	if err != nil {
		return nil, errConfig
	}
	slack := Slack{Team: c.Team, Channel: c.Channel, ChannelName: c.ChannelName, BotUser: c.BotUser, Token: env("SLACK_BOT_USER_OAUTH_TOKEN")}
	leads := [2]string(c.Leads)
	if checkOnly {
		return newCheck(svc, c.Spreadsheet, leads, slack), nil
	}
	return &worker{book: c.Spreadsheet, leads: leads, key: env("OPENAI_API_KEY"), svc: svc, now: time.Now, interval: 1100 * time.Millisecond, slack: slack}, nil
}

// 確認処理には予約、AI判定、投稿の依存を渡さない。
type connectionCheck struct {
	read      func(context.Context) (Ledger, error)
	members   func(context.Context) (map[string]bool, error)
	book, bot string
	leads     [2]string
}

func newCheck(svc *sheets.Service, book string, leads [2]string, slack Slack) connectionCheck {
	return connectionCheck{
		read:    func(ctx context.Context) (Ledger, error) { return ReadLedger(ctx, svc, book) },
		members: slack.Members, book: book, bot: slack.BotUser, leads: leads,
	}
}

// URLを変えても台帳の配信予約に使うKindは変えない。
var cronJobs = map[string]Kind{
	"/recruit/remind/week":   Week,
	"/recruit/remind/meal":   Meal,
	"/recruit/remind/eve":    Eve,
	"/recruit/remind/follow": Follow,
	"/recruit/summary":       Summary,
}

// CronPaths は確認・配信に共通のジョブ経路を返す。
func CronPaths() []string { return slices.Sorted(maps.Keys(cronJobs)) }

func (c connectionCheck) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	serveJob(rw, r, "/tasks/check", func(ctx context.Context, k Kind) (string, int, error) {
		stage, err := c.Check(ctx)
		return stage, 0, err
	})
}

func (w *worker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	serveJob(rw, r, "/tasks", func(ctx context.Context, k Kind) (string, int, error) {
		now := w.now()
		if Due(now, k) {
			return w.run(ctx, now, k)
		}
		if k == Week {
			// 既存の時間外の週次疎通確認も維持する。
			stage, err := newCheck(w.svc, w.book, w.leads, w.slack).Check(ctx)
			return stage, 0, err
		}
		return "outside-window", 0, nil
	})
}

func serveJob(rw http.ResponseWriter, r *http.Request, prefix string, run func(context.Context, Kind) (string, int, error)) {
	// App Engine strips externally supplied cron headers. The service's
	// app.yaml also restricts the task routes to login: admin.
	if r.Method != http.MethodGet || r.Header.Get("X-Appengine-Cron") != "true" ||
		len(r.Header.Values("X-Appengine-Cron")) != 1 || r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 {
		rw.WriteHeader(http.StatusForbidden)
		return
	}
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	k, known := cronJobs[path]
	if !ok || !known {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	stage, sent, err := run(ctx, k)
	// Do not log response bodies, credentials, spreadsheet contents or IDs.
	log.Printf("recruit-reminder job=%s stage=%s sent=%d failed=%t", k, stage, sent, err != nil)
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func (c connectionCheck) Check(ctx context.Context) (string, error) {
	ledger, err := c.read(ctx)
	if err != nil {
		return "check-ledger", err
	}
	if _, err := c.targets(ctx, ledger); err != nil {
		return "check-destination", err
	}
	return "check-ok", nil
}

func (c connectionCheck) targets(ctx context.Context, ledger Ledger) (Targets, error) {
	inChannel, err := c.members(ctx)
	if err != nil {
		return Targets{}, err
	}
	t := Targets{Leads: c.leads, Members: make(map[string]string),
		URL: fmt.Sprintf("https://docs.google.com/spreadsheets/d/%s/edit#gid=%d", c.book, ledger.GID)}
	verified := make(map[string]bool)
	for label, id := range ledger.Members {
		if inChannel[id] && id != c.bot {
			t.Members[label] = id
			verified[id] = true
		}
	}
	if !verified[t.Leads[0]] || !verified[t.Leads[1]] {
		return Targets{}, errSlackMembers
	}
	return t, nil
}

// run reserves even an empty batch. A rerun must not pick up newly entered
// rows after the scheduled snapshot, nor resend a partially delivered thread.
func (w *worker) run(ctx context.Context, now time.Time, k Kind) (string, int, error) {
	ledger, err := ReadLedger(ctx, w.svc, w.book)
	if err != nil {
		return "ledger", 0, err
	}
	plan := Select(now, k, ledger.People)
	var targets Targets
	if !plan.Empty() {
		targets, err = newCheck(w.svc, w.book, w.leads, w.slack).targets(ctx, ledger)
		if err != nil {
			return "destination", 0, err
		}
	}
	ok, err := Claim(ctx, w.svc, w.book, now, k)
	if err != nil {
		return "reservation", 0, err
	}
	if !ok {
		return "already-reserved", 0, nil
	}
	if plan.Empty() {
		return "empty", 0, nil
	}
	posts := Render(plan, targets, Questions(ctx, w.key, plan))
	var parent string
	for i, p := range posts {
		thread := ""
		if p.Reply {
			thread = parent
		}
		ts, err := w.send(ctx, p, thread)
		if err != nil {
			return "posting", i, err
		}
		if i == 0 {
			parent = ts
		}
	}
	return "complete", len(posts), nil
}

func (w *worker) send(ctx context.Context, post Post, thread string) (string, error) {
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	if delay := time.Until(w.nextSend); delay > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(delay):
		}
	}
	ts, err := w.slack.Send(ctx, post, thread)
	w.nextSend = time.Now().Add(w.interval)
	return ts, err
}
