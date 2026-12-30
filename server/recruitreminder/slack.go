package recruitreminder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Slack is bound to one workspace, bot and channel by deployment settings.
// The ledger cannot choose a Slack endpoint, channel or bot identity.
type Slack struct {
	Token, Team, Channel, ChannelName, BotUser string
	HTTP                                       *http.Client
}

var (
	slackChannelPattern = regexp.MustCompile(`^[CG][A-Z0-9]{8,13}$`)
	slackTSPattern      = regexp.MustCompile(`^[1-9][0-9]{9,11}\.[0-9]{6}$`)
	errSlackAPI         = errors.New("reminder Slack request failed")
	errSlackIdentity    = errors.New("reminder Slack workspace, bot or channel mismatch")
	errSlackMembers     = errors.New("incomplete reminder Slack membership")
	errSlackDelivery    = errors.New("unconfirmed reminder Slack delivery")
	errSlackPost        = errors.New("invalid reminder Slack post")
)

func (s Slack) configured() bool {
	return strings.TrimSpace(s.Token) != "" && s.Team != "" && s.ChannelName != "" &&
		slackChannelPattern.MatchString(s.Channel) && memberIDPattern.MatchString(s.BotUser)
}

// Don't propagate URL, request, response or transport errors into logs. Slack
// can include message text, profile data and private metadata even in errors.
func (s Slack) request(ctx context.Context, endpoint string, params url.Values, body any, out any) error {
	method := http.MethodGet
	var payload []byte
	switch endpoint {
	case "auth.test", "conversations.info", "conversations.members":
	case "chat.postMessage":
		method = http.MethodPost
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return errSlackAPI
		}
	default:
		return errSlackAPI
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://slack.com/api/"+endpoint, bytes.NewReader(payload))
	if err != nil {
		return errSlackAPI
	}
	req.URL.RawQuery = params.Encode()
	req.Header.Set("Authorization", "Bearer "+s.Token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	// No OAuth forwarding on redirects or persistent cookie jar.
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.HTTP != nil {
		client.Transport = s.HTTP.Transport
		if s.HTTP.Timeout > 0 && s.HTTP.Timeout < client.Timeout {
			client.Timeout = s.HTTP.Timeout
		}
	}
	res, err := client.Do(req)
	if err != nil {
		return errSlackAPI
	}
	// A 429 explicitly rejects the post. Retry once only when Slack gives a
	// single, short delay. Never repeat a request whose delivery is unknown.
	if method == http.MethodPost && res.StatusCode == http.StatusTooManyRequests {
		res.Body.Close()
		values := res.Header.Values("Retry-After")
		if len(values) != 1 {
			return errSlackAPI
		}
		seconds, err := strconv.Atoi(values[0])
		if err != nil || seconds < 1 || seconds > 15 || strconv.Itoa(seconds) != values[0] {
			return errSlackAPI
		}
		select {
		case <-ctx.Done():
			return errSlackAPI
		case <-time.After(time.Duration(seconds) * time.Second):
		}
		if ctx.Err() != nil {
			return errSlackAPI
		}
		retry := req.Clone(ctx)
		retry.Body = io.NopCloser(bytes.NewReader(payload))
		res, err = client.Do(retry)
		if err != nil {
			return errSlackAPI
		}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errSlackAPI
	}
	const maxSize = 2 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxSize+1))
	if err != nil || len(data) > maxSize || json.Unmarshal(data, out) != nil {
		return errSlackAPI
	}
	return nil
}

// Members verifies the destination before loading the complete membership.
// Fail closed on missing pages to avoid reporting a partial set as authoritative.
func (s Slack) Members(ctx context.Context) (map[string]bool, error) {
	if !s.configured() {
		return nil, errSlackIdentity
	}
	var auth struct {
		OK   bool   `json:"ok"`
		Team string `json:"team_id"`
		User string `json:"user_id"`
		Bot  string `json:"bot_id"`
	}
	if err := s.request(ctx, "auth.test", nil, nil, &auth); err != nil {
		return nil, err
	}
	if !auth.OK || auth.Team != s.Team || auth.User != s.BotUser || strings.TrimSpace(auth.Bot) == "" {
		return nil, errSlackIdentity
	}
	params := url.Values{"channel": {s.Channel}}
	var info struct {
		OK      bool `json:"ok"`
		Channel struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Member    bool   `json:"is_member"`
			Archived  bool   `json:"is_archived"`
			Shared    bool   `json:"is_shared"`
			ExtShared bool   `json:"is_ext_shared"`
			OrgShared bool   `json:"is_org_shared"`
			Pending   bool   `json:"is_pending_ext_shared"`
			IM        bool   `json:"is_im"`
			MPIM      bool   `json:"is_mpim"`
		} `json:"channel"`
	}
	if err := s.request(ctx, "conversations.info", params, nil, &info); err != nil {
		return nil, err
	}
	c := info.Channel
	if !info.OK || c.ID != s.Channel || c.Name != s.ChannelName || !c.Member || c.Archived || c.Shared || c.ExtShared || c.OrgShared || c.Pending || c.IM || c.MPIM {
		return nil, errSlackIdentity
	}
	params.Set("limit", "200")
	members := make(map[string]bool)
	seen := make(map[string]bool)
	for page := 0; page < 100; page++ {
		var batch struct {
			OK       bool     `json:"ok"`
			IDs      []string `json:"members"`
			Metadata struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := s.request(ctx, "conversations.members", params, nil, &batch); err != nil {
			return nil, err
		}
		if !batch.OK || batch.IDs == nil {
			return nil, errSlackMembers
		}
		for _, id := range batch.IDs {
			if !memberIDPattern.MatchString(id) {
				return nil, errSlackMembers
			}
			members[id] = true
		}
		next := strings.TrimSpace(batch.Metadata.Cursor)
		if next == "" {
			return members, nil
		}
		if seen[next] || len(next) > 4096 {
			return nil, errSlackMembers
		}
		seen[next] = true
		params.Set("cursor", next)
	}
	return nil, errSlackMembers
}

// Send handles a single bounded rate-limit retry internally. A returned error
// may mean Slack accepted the message, so the caller must not retry it.
func (s Slack) Send(ctx context.Context, post Post, parentTS string) (string, error) {
	if !s.configured() || strings.TrimSpace(post.Text) == "" || post.Reply != (parentTS != "") || (post.Reply && !slackTSPattern.MatchString(parentTS)) {
		return "", errSlackPost
	}
	payload := map[string]any{
		"channel": s.Channel, "text": post.Text, "mrkdwn": true, "link_names": false,
		"unfurl_links": false, "unfurl_media": false, "reply_broadcast": false,
	}
	if post.Reply {
		payload["thread_ts"] = parentTS
	}
	var sent struct {
		OK      bool   `json:"ok"`
		Channel string `json:"channel"`
		TS      string `json:"ts"`
		Message struct {
			User   string `json:"user"`
			TS     string `json:"ts"`
			Parent string `json:"thread_ts"`
		} `json:"message"`
	}
	if err := s.request(ctx, "chat.postMessage", nil, payload, &sent); err != nil {
		return "", errSlackDelivery
	}
	if !sent.OK || sent.Channel != s.Channel || !slackTSPattern.MatchString(sent.TS) ||
		sent.Message.User != s.BotUser || sent.Message.Parent != parentTS || sent.TS == parentTS ||
		(sent.Message.TS != "" && sent.Message.TS != sent.TS) {
		return "", errSlackDelivery
	}
	return sent.TS, nil
}
