package instagramdm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// CronPath は確認・配信に共通のDM同期経路。
const CronPath = "/recruit/instagram-dm/sync"

type config struct {
	Project     string   `json:"project"`
	Bucket      string   `json:"bucket"`
	Mode        string   `json:"mode"`
	Team        string   `json:"team"`
	Channel     string   `json:"channel"`
	ChannelName string   `json:"channel_name"`
	Bot         string   `json:"bot_user"`
	Leads       []string `json:"leads"`
	AccountID   string   `json:"instagram_id"`
	Username    string   `json:"instagram_username"`
}

var errConfig = errors.New("invalid instagram configuration")

func parseConfig(env func(string) string) (config, error) {
	var c config
	dec := json.NewDecoder(strings.NewReader(env("INSTAGRAM_DM_CONFIG_JSON")))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(any)) != io.EOF ||
		(env("GAE_SERVICE") != "default" && env("GAE_SERVICE") != "dev") || c.Project != env("GOOGLE_CLOUD_PROJECT") ||
		c.Mode != env("HUB_DM_MODE") || !regexp.MustCompile("^[a-z][a-z0-9-]{4,28}[a-z0-9]$").MatchString(c.Project) ||
		!regexp.MustCompile("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$").MatchString(c.Bucket) ||
		!regexp.MustCompile("^[a-z0-9_-]{1,80}$").MatchString(c.ChannelName) ||
		!regexp.MustCompile("^[1-9][0-9]{0,24}$").MatchString(c.AccountID) ||
		!igUsername.MatchString(c.Username) || len(c.Leads) != 2 ||
		(c.Mode != "check" && c.Mode != "live") || strings.TrimSpace(env("OPENAI_API_KEY")) == "" ||
		!c.slack(env).valid() {
		return config{}, errConfig
	}
	return c, nil
}
func (c config) slack(env func(string) string) Slack {
	return Slack{Token: env("SLACK_BOT_USER_OAUTH_TOKEN"), Team: c.Team, Channel: c.Channel, ChannelName: c.ChannelName, Bot: c.Bot, Owners: [2]string(c.Leads)}
}

type counts struct{ sent, blocked, windows int }
type worker struct {
	path, mode string
	token      func(context.Context) (string, error)
	execute    func(context.Context, string, int64) (counts, error)
}

func NewHandler(ctx context.Context, env func(string) string) (http.Handler, error) {
	c, err := parseConfig(env)
	if err != nil {
		return nil, err
	}
	st, err := newCloudStore(ctx, c.Project, c.Bucket, c.Mode == "check")
	if err != nil {
		return nil, errConfig
	}
	st.dev = env("GAE_SERVICE") == "dev"
	slack := c.slack(env)
	scope := fingerprint(c.Project, c.Team, c.Channel, c.Bot, c.AccountID)
	source := func(token string) Instagram {
		return Instagram{Token: token, AccountID: c.AccountID, Username: c.Username}
	}
	if c.Mode == "check" {
		verify, load := slack.Verify, st.Load
		return &worker{
			path: "/tasks/check" + CronPath, mode: "check", token: st.Token,
			execute: func(ctx context.Context, token string, now int64) (counts, error) {
				check := connectionCheck{source(token), verify, load, scope}
				return counts{}, check.Check(ctx, now)
			},
		}, nil
	}
	ai := Classifier{APIKey: env("OPENAI_API_KEY"), Model: "gpt-4o-mini"}
	return &worker{
		path: "/tasks" + CronPath, mode: "live", token: st.Token,
		execute: func(ctx context.Context, token string, now int64) (counts, error) {
			job := syncer{source: source(token), slack: slack, ai: ai, store: st, scope: scope}
			err := job.run(ctx, now)
			return counts{job.sent, job.blocked, job.windows}, err
		},
	}, nil
}

// URLやヘッダーで通知先、起点、実行モードを変更することはできない。
func (w *worker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.EscapedPath() != w.path || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		r.Header.Get("X-Appengine-Cron") != "true" || len(r.Header.Values("X-Appengine-Cron")) != 1 || r.ContentLength != 0 {
		rw.WriteHeader(http.StatusForbidden)
		return
	}
	// panicや外部サービスの応答に本文・トークンが含まれても出力しない。
	defer func() {
		if recover() != nil {
			log.Print("instagram-dm stage=panic")
			rw.WriteHeader(http.StatusInternalServerError)
		}
	}()
	ctx, cancel := context.WithTimeout(r.Context(), 95*time.Second)
	defer cancel()
	token, err := w.token(ctx)
	if err != nil || token == "" {
		log.Print("instagram-dm stage=credential")
		rw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	job, err := w.execute(ctx, token, time.Now().Unix())
	stage := "ok"
	if err != nil {
		stage = map[error]string{errState: "state", errVerify: "slack-scope", errIGScope: "account", errRead: "inbox", errDecision: "classification", errStop: "slack-thread", errDelivery: "delivery", ErrUncertain: "unconfirmed", ErrWindowFull: "window"}[err]
		if stage == "" {
			stage = "failed"
		}
	}
	log.Printf("instagram-dm mode=%s stage=%s sent=%d blocked=%d windows=%d", w.mode, stage, job.sent, job.blocked, job.windows)
	if err != nil {
		rw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}
