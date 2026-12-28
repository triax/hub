package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/slack-go/slack"
	"github.com/triax/hub/server/recruit"
	ledger "github.com/triax/hub/server/recruit/sheets"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

type prodSlack struct {
	api                  *slack.Client
	team, channel, sheet string
	roles                []string
}

func (m prodSlack) Allowed(ctx context.Context, actor string) (bool, error) {
	// The requester must still see the private source, even if also in another executive group.
	source, role := false, false
	for _, ch := range m.roles {
		cur := ""
		for {
			members, next, e := m.api.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{ChannelID: ch, Cursor: cur, Limit: 200})
			if e != nil {
				return false, e
			}
			for _, u := range members {
				if u == actor {
					role = true
					if ch == m.channel {
						source = true
					}
				}
			}
			if source && role {
				return true, nil
			}
			if next == "" {
				break
			}
			if next == cur {
				return false, recruit.ErrInvalid
			}
			cur = next
		}
		if ch == m.channel && !source {
			return false, nil
		}
	}
	return source && role, nil
}
func (m prodSlack) Permalink(ctx context.Context, ts string) (string, error) {
	return m.api.GetPermalinkContext(ctx, &slack.PermalinkParameters{Channel: m.channel, Ts: ts})
}
func (m prodSlack) Ask(ctx context.Context, q recruit.Review) (string, error) {
	title, blocks := productionQuestion(q)
	ch, ts, err := m.api.PostMessageContext(ctx, m.channel, slack.MsgOptionText(title, true), slack.MsgOptionBlocks(blocks...), slack.MsgOptionTS(threadOf(q.Source)), slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
	if err != nil {
		return "", err
	}
	if ch != m.channel || !prodTS.MatchString(ts) {
		return "", recruit.ErrInvalid
	}
	return ts, nil
}
func (m prodSlack) Close(ctx context.Context, ts, text string) error {
	_, _, _, err := m.api.UpdateMessageContext(ctx, m.channel, ts, slack.MsgOptionText(text, true), slack.MsgOptionBlocks(recruitPlain(text)))
	return err
}
func (m prodSlack) Summary(ctx context.Context, d recruit.Daily) error {
	body := productionSummary(d, "https://docs.google.com/spreadsheets/d/"+m.sheet+"/edit")
	// Recover from a previous successful post followed by a lost acknowledgement.
	info, err := m.api.AuthTestContext(ctx)
	if err != nil {
		return err
	}
	if info == nil || info.TeamID != m.team || info.UserID == "" {
		return recruit.ErrDenied
	}
	header := strings.Join(strings.SplitN(body, "\n", 3)[:2], "\n")
	params := &slack.GetConversationHistoryParameters{ChannelID: m.channel, Limit: 100, Oldest: strconv.FormatInt(d.Until.Unix(), 10)}
	for {
		page, err := m.api.GetConversationHistoryContext(ctx, params)
		if err != nil {
			return err
		}
		for _, msg := range page.Messages {
			if msg.User == info.UserID && strings.HasPrefix(msg.Text, header) {
				return nil
			}
		}
		next := page.ResponseMetaData.NextCursor
		if next == "" {
			break
		}
		if next == params.Cursor {
			return recruit.ErrInvalid
		}
		params.Cursor = next
	}
	_, _, err = m.api.PostMessageContext(ctx, m.channel, slack.MsgOptionText(body, false), slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
	return err
}

type prodWorker struct {
	store   prodStateStore
	service prodRun
	slack   prodSlack
	queue   string
}

type prodStateStore interface {
	locked(context.Context, func(*prodState, func() error) error) error
}

func productionRoles(source, s string) ([]string, error) {
	seen := map[string]bool{}
	roles := []string{source}
	for _, ch := range strings.Split(s, ",") {
		ch = strings.TrimSpace(ch)
		if !prodChannel.MatchString(ch) || seen[ch] {
			return nil, recruit.ErrInvalid
		}
		seen[ch] = true
		if ch != source {
			roles = append(roles, ch)
		}
	}
	if len(seen) != 4 || !seen[source] {
		return nil, recruit.ErrInvalid
	}
	return roles, nil
}

// Serve only the task endpoints under the dedicated worker identity. Do not
// grant the default Hub or dev service account access to the recruiting ledger.
func NewProductionWorker(ctx context.Context, get func(string) string) (http.Handler, error) {
	// Require an explicit opt-in before contacting metadata or any data service.
	if get("RECRUIT_STATE_BACKEND") != "sheets-v1" || get("RECRUIT_DATABASE_ID") != "" {
		return nil, recruit.ErrInvalid
	}
	team, ch, id := get("RECRUIT_TEAM_ID"), get("RECRUIT_REVIEW_CHANNEL"), get("RECRUIT_SHEET_ID")
	roles, err := productionRoles(ch, get("RECRUIT_EXEC_CHANNEL_IDS"))
	if err != nil {
		return nil, err
	}
	proj, queue := get("GOOGLE_CLOUD_PROJECT"), get("RECRUIT_QUEUE")
	token := get("SLACK_BOT_USER_OAUTH_TOKEN")
	bot := Bot{ChatGPT: NewOpenAIChat(get("OPENAI_API_KEY"))}
	if get("GAE_SERVICE") != productionService || get("GAE_APPLICATION") == "" || get("HUB_RECRUIT_MODE") != "worker" || proj == "" || !prodTeam.MatchString(team) || !regexp.MustCompile(`^[a-zA-Z0-9_-]{20,}$`).MatchString(id) || queue == "" || queue == DefaultCloudTasksQueue || token == "" || bot.ChatGPT == nil {
		return nil, recruit.ErrInvalid
	}
	actual, e := metadata.EmailWithContext(ctx, "default")
	if e != nil || actual != "recruit-writer@"+proj+".iam.gserviceaccount.com" {
		return nil, recruit.ErrDenied
	}
	sheetsClient, e := sheets.NewService(ctx, option.WithScopes(sheets.SpreadsheetsScope))
	if e != nil {
		return nil, e
	}
	m := prodSlack{api: slack.New(token), team: team, channel: ch, sheet: id, roles: roles}
	run := prodRun{team: team, channel: ch, chat: m, book: ledger.NewProduction(sheetsClient, id), extract: bot.extractProduction}
	store := newProdStore(sheetsClient, id, prodKey(team, ch, id))
	return &prodWorker{store: store, service: run, slack: m, queue: queue}, nil
}
func (w *prodWorker) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	taskName := req.Header.Get("X-AppEngine-TaskName")
	if req.Method != http.MethodPost || req.URL.Path != prodWorkerURI || req.Header.Get("X-AppEngine-QueueName") != w.queue ||
		taskName == "" || req.Header.Get("X-AppEngine-Cron") != "" {
		http.NotFound(out, req)
		return
	}
	var job prodJob
	dec := json.NewDecoder(http.MaxBytesReader(out, req.Body, 300000))
	dec.DisallowUnknownFields()
	if dec.Decode(&job) != nil || dec.Decode(&struct{}{}) != io.EOF || job.Channel != w.service.channel || job.Team != w.service.team {
		out.WriteHeader(http.StatusBadRequest)
		return
	}
	var until time.Time
	if job.Daily != "" || strings.HasPrefix(taskName, "recruit-daily-") {
		// The queue may retry after midnight. Never recompute the date from the
		// worker clock, and never let a report or button click trigger a digest.
		day, err := time.ParseInLocation(time.DateOnly, job.Daily, prodJST)
		until = day.Add(9 * time.Hour)
		if err != nil || job != (prodJob{Team: w.service.team, Channel: w.service.channel, Daily: job.Daily}) ||
			taskName != job.dailyTaskName() || until.After(time.Now()) {
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		// Counts are kept for three days. After a two-day delay the oldest
		// entries of this 24-hour window may have been pruned.
		if time.Since(until) > 48*time.Hour {
			log.Print("[recruit] skipped expired summary window")
			out.WriteHeader(http.StatusNoContent)
			return
		}
	}
	ctx, cancel := context.WithTimeout(req.Context(), 4*time.Minute)
	defer cancel()
	info, err := w.slack.api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: w.service.channel})
	if err != nil || info == nil || info.ID != w.service.channel || info.IsExtShared || !info.IsPrivate || !info.IsMember {
		log.Print("[recruit] channel access unavailable")
		out.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	err = w.store.locked(ctx, func(s *prodState, save func() error) error {
		if !until.IsZero() {
			return w.service.daily(ctx, s, until, save)
		}
		return w.service.process(ctx, s, job, time.Now(), save)
	})
	switch {
	case err == nil:
		out.WriteHeader(http.StatusOK)
	case errors.Is(err, recruit.ErrDenied):
		log.Print("[recruit] rejected action outside authorized scope")
		out.WriteHeader(http.StatusOK)
	default:
		log.Printf("[recruit] processing deferred (daily=%t, conflict=%t, busy=%t)", !until.IsZero(), errors.Is(err, recruit.ErrConflict), errors.Is(err, errProdBusy))
		out.WriteHeader(http.StatusServiceUnavailable)
	}
}
