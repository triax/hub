package instagramdm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Slack の認証情報と宛先はデプロイ設定のみから与える。
// 受信した DM からチャンネルやメンション先を決めない。
type Slack struct {
	Token, Team, Bot, Channel, ChannelName string
	Owners                                 [2]string
	HTTP                                   *http.Client
}

var (
	// ErrUncertain は Slack が既に投稿を受け付けた可能性を表す。自動再送しない。
	ErrUncertain   = errors.New("instagram: Slack delivery uncertain")
	errSlack       = errors.New("instagram: Slack operation failed")
	errSlackTarget = errors.New("instagram: invalid Slack destination")
	slackUserID    = regexp.MustCompile(`^[UW][A-Z0-9]{8,31}$`)
	slackChannelID = regexp.MustCompile(`^[CG][A-Z0-9]{8,31}$`)
	slackTeamID    = regexp.MustCompile(`^T[A-Z0-9]{8,31}$`)
	slackTS        = regexp.MustCompile(`^[1-9][0-9]{9,11}\.[0-9]{6}$`)
	handlePattern  = regexp.MustCompile(`^[a-zA-Z0-9._]{1,30}$`)
)

func (s Slack) valid() bool {
	return s.Token != "" && !strings.ContainsAny(s.Token, " \r\n\t") &&
		slackTeamID.MatchString(s.Team) && slackUserID.MatchString(s.Bot) && slackChannelID.MatchString(s.Channel) &&
		slackUserID.MatchString(s.Owners[0]) && slackUserID.MatchString(s.Owners[1]) &&
		s.Owners[0] != s.Owners[1] && s.Owners[0] != s.Bot && s.Owners[1] != s.Bot
}

// リダイレクトや接続先の変更を許さず、エラーにもDM・認証情報・IDを含めない。
func (s Slack) request(ctx context.Context, endpoint string, q url.Values, body any, out any) error {
	if !s.valid() {
		return errSlackTarget
	}
	method := http.MethodGet
	failure := errSlack
	var data []byte
	switch endpoint {
	case "auth.test":
		method = http.MethodPost
	case "conversations.info", "conversations.replies":
		q.Set("channel", s.Channel)
	case "chat.postMessage":
		method, failure = http.MethodPost, ErrUncertain
		var err error
		if data, err = json.Marshal(body); err != nil {
			return errSlack
		}
	default:
		return errSlack
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://slack.com/api/"+endpoint, bytes.NewReader(data))
	if err != nil || ctx.Err() != nil {
		return errSlack
	}
	req.URL.RawQuery = q.Encode()
	req.Header.Set("Authorization", "Bearer "+s.Token)
	if len(data) > 0 {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.HTTP != nil {
		client.Transport = s.HTTP.Transport
		if s.HTTP.Timeout > 0 && s.HTTP.Timeout < client.Timeout {
			client.Timeout = s.HTTP.Timeout
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return failure
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errSlack
	}
	if resp.StatusCode != http.StatusOK {
		return failure
	}
	const max = 2 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	var status struct {
		OK   *bool  `json:"ok"`
		Code string `json:"error"`
	}
	if err != nil || len(b) > max || json.Unmarshal(b, &status) != nil || status.OK == nil {
		return failure
	}
	if !*status.OK {
		// Slack の internal_error や fatal_error には一部成功が含まれうる。
		switch status.Code {
		case "invalid_auth", "account_inactive", "token_revoked", "token_expired", "missing_scope", "channel_not_found", "not_in_channel", "thread_not_found", "is_archived", "restricted_action", "not_allowed_token_type", "ratelimited", "invalid_blocks", "invalid_arguments", "msg_too_long", "no_permission", "cannot_reply_to_message":
			return errSlack
		default:
			return failure
		}
	}
	if status.Code != "" || json.Unmarshal(b, out) != nil {
		return failure
	}
	return nil
}

// Verify は各バッチで最初の Slack 読み書きより前に実行する。
func (s Slack) Verify(ctx context.Context) error {
	var auth struct {
		Team string `json:"team_id"`
		User string `json:"user_id"`
		Bot  string `json:"bot_id"`
	}
	if err := s.request(ctx, "auth.test", nil, nil, &auth); err != nil {
		return err
	}
	if auth.Team != s.Team || auth.User != s.Bot || strings.TrimSpace(auth.Bot) == "" {
		return errSlackTarget
	}
	var info struct {
		Channel struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Member   bool   `json:"is_member"`
			Private  bool   `json:"is_private"`
			Archived *bool  `json:"is_archived"`
			Shared   *bool  `json:"is_shared"`
			External *bool  `json:"is_ext_shared"`
			Org      *bool  `json:"is_org_shared"`
			Pending  *bool  `json:"is_pending_ext_shared"`
			IM       bool   `json:"is_im"`
			MPIM     bool   `json:"is_mpim"`
		} `json:"channel"`
	}
	if err := s.request(ctx, "conversations.info", url.Values{}, nil, &info); err != nil {
		return err
	}
	ch := info.Channel
	if ch.ID != s.Channel || s.ChannelName == "" || ch.Name != s.ChannelName || !ch.Member || !ch.Private || ch.IM || ch.MPIM {
		return errSlackTarget
	}
	for _, flag := range []*bool{ch.Archived, ch.Shared, ch.External, ch.Org, ch.Pending} {
		if flag == nil || *flag {
			return errSlackTarget
		}
	}
	return nil
}

func (s Slack) send(ctx context.Context, root, summary string, blocks []any) (string, error) {
	if root != "" && !slackTS.MatchString(root) {
		return "", errSlackTarget
	}
	payload := map[string]any{
		"channel": s.Channel, "text": summary, "blocks": blocks, "parse": "none", "link_names": false,
		"unfurl_links": false, "unfurl_media": false, "reply_broadcast": false,
	}
	if root != "" {
		payload["thread_ts"] = root
	}
	var sent struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
		Message struct {
			User string `json:"user"`
			TS   string `json:"ts"`
			Root string `json:"thread_ts"`
		} `json:"message"`
	}
	if err := s.request(ctx, "chat.postMessage", nil, payload, &sent); err != nil {
		return "", err
	}
	if sent.Channel != s.Channel || !slackTS.MatchString(sent.TS) || sent.Message.User != s.Bot ||
		sent.Message.Root != root || sent.TS == root || (sent.Message.TS != "" && sent.Message.TS != sent.TS) {
		return "", ErrUncertain
	}
	return sent.TS, nil
}

func slackSection(kind, text string) any {
	return map[string]any{"type": "section", "text": map[string]string{"type": kind, "text": text}}
}

// Slack の section は最大 3,000 文字。エスケープした実体参照や Unicode を壊さず区切る。
func slackBody(text string) []any {
	var blocks []any
	var chunk strings.Builder
	units := 0
	for _, r := range text {
		var part string
		switch r {
		case '&':
			part = "&amp;"
		case '<':
			part = "&lt;"
		case '>':
			part = "&gt;"
		case '\n', '\t':
			part = string(r)
		default:
			if r < 32 || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 {
				continue
			}
			part = string(r)
		}
		width := utf8.RuneCountInString(part)
		if r > 0xffff {
			width++
		}
		if units+width > 3000 {
			blocks = append(blocks, slackSection("plain_text", chunk.String()))
			chunk.Reset()
			units = 0
		}
		chunk.WriteString(part)
		units += width
	}
	if chunk.Len() > 0 {
		blocks = append(blocks, slackSection("plain_text", chunk.String()))
	}
	return blocks
}

const inboxLink = "<https://www.instagram.com/direct/inbox/|Instagramの受信箱を開く>"

// Notify は親投稿でだけ2人を呼び、以降は同じスレッドに集約する。
// ロック画面や通知プレビュー用の text にはDM本文を含めない。
func (s Slack) Notify(ctx context.Context, root, username, body string, at time.Time, outgoing bool) (string, error) {
	if outgoing && root == "" || at.IsZero() || len(body) > 128<<10 || !utf8.ValidString(body) {
		return "", errSlack
	}
	caption := "📥 InstagramでDMを受信"
	if outgoing {
		caption = "📤 公式Instagramから返信"
	} else if name := strings.TrimPrefix(username, "@"); handlePattern.MatchString(name) {
		switch strings.ToLower(name) {
		case "here", "channel", "everyone":
			name = "\u200b" + name
		}
		caption = "📥 @" + name + " からDMを受信"
	}
	caption += "　" + at.In(time.FixedZone("JST", 9*3600)).Format("2006/01/02 15:04 JST")
	if root == "" {
		caption += "\n<@" + s.Owners[0] + "> <@" + s.Owners[1] + ">"
	}
	blocks := []any{slackSection("mrkdwn", caption)}
	body = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(body)
	parts := slackBody(body)
	if len(parts) == 0 || strings.TrimSpace(body) == "" {
		parts = []any{slackSection("plain_text", "テキスト以外のメッセージです。Instagramで内容を確認してください。")}
	}
	blocks = append(blocks, parts...)
	if root == "" {
		blocks = append(blocks, slackSection("mrkdwn", inboxLink+"　·　催促を止める場合は、このスレッドでBotにメンションして「リマインド停止」と投稿してください。"))
	}
	if len(blocks) > 50 {
		return "", errSlack
	}
	return s.send(ctx, root, caption, blocks)
}

func (s Slack) Remind(ctx context.Context, root string) (string, error) {
	if root == "" {
		return "", errSlackTarget
	}
	const notice = "⏰ 最後のDMから24時間が経ちました。Instagramで返信をご確認ください。"
	return s.send(ctx, root, notice, []any{slackSection("mrkdwn", notice+"\n"+inboxLink)})
}

var (
	stopMention = regexp.MustCompile(`^<@([UW][A-Z0-9]{8,31})(?:\|[^<>\n]+)?>\s*(.+)$`)
	stopPhrase  = regexp.MustCompile(`^(?:この(?:件|人|スレッド)(?:は|の|については)?[、,]?)?` +
		`(?:次の(?:DM|メッセージ|連絡|新着)(?:が(?:来る|届く))?まで(?:は)?[、,]?)?` +
		`(?:(?:一旦|いったん)?(?:リマインド|通知)?(?:を|は)?(?:一旦|いったん)?` +
		`(?:停止(?:して)?|終了(?:して)?|止めて|とめて|ストップ(?:して)?|不要)` +
		`(?:ください|下さい|お願いします|でお願いします|で大丈夫です|です)?` +
		`|(?:もう)?(?:返信|返事)(?:は)?不要(?:です|でお願いします)?|もう大丈夫(?:です)?)$`)
)

// IsStopCommand は明示的にこのBotを宛先にした単独の停止依頼だけを受け付ける。
func IsStopCommand(text, bot string) bool {
	m := stopMention.FindStringSubmatch(strings.TrimSpace(text))
	if len(m) != 3 || m[1] != bot {
		return false
	}
	b := strings.NewReplacer(" ", "", "　", "", "\t", "", "ＤＭ", "DM", "dm", "DM").Replace(m[2])
	return stopPhrase.MatchString(strings.TrimRight(b, "。.!！、,〜~"))
}

func slackLater(a, b string) bool {
	return len(a) > len(b) || len(a) == len(b) && a > b
}

// Stopped は最後の受信通知以降の、対象2人の未編集の返信だけを調べる。
// ページ欠落や通信失敗を「停止なし」と扱って催促を誤送信しない。
func (s Slack) Stopped(ctx context.Context, root, after string) (bool, error) {
	if !slackTS.MatchString(root) || !slackTS.MatchString(after) || slackLater(root, after) {
		return false, errSlackTarget
	}
	q := url.Values{"ts": {root}, "oldest": {after}, "inclusive": {"false"}, "limit": {"15"}}
	seen := make(map[string]bool)
	for range 20 {
		var page struct {
			Messages []struct {
				Type    string          `json:"type"`
				TS      string          `json:"ts"`
				Root    string          `json:"thread_ts"`
				Channel string          `json:"channel"`
				User    string          `json:"user"`
				Text    string          `json:"text"`
				Bot     string          `json:"bot_id"`
				Subtype string          `json:"subtype"`
				Edited  json.RawMessage `json:"edited"`
				Hidden  bool            `json:"hidden"`
			} `json:"messages"`
			More     bool `json:"has_more"`
			Metadata struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := s.request(ctx, "conversations.replies", q, nil, &page); err != nil {
			return false, err
		}
		if page.Messages == nil {
			return false, errSlack
		}
		for _, m := range page.Messages {
			if m.Type != "message" || m.Root != root || (m.Channel != "" && m.Channel != s.Channel) ||
				(m.User != s.Owners[0] && m.User != s.Owners[1]) || m.Bot != "" || m.Subtype != "" || m.Edited != nil || m.Hidden {
				continue
			}
			if !slackTS.MatchString(m.TS) {
				return false, errSlack
			}
			if slackLater(m.TS, after) && IsStopCommand(m.Text, s.Bot) {
				return true, nil
			}
		}
		next := page.Metadata.Cursor
		if next == "" {
			if page.More {
				return false, errSlack
			}
			return false, nil
		}
		if len(next) > 4096 || strings.TrimSpace(next) != next || seen[next] {
			return false, errSlack
		}
		seen[next] = true
		q.Set("cursor", next)
	}
	return false, errSlack
}
