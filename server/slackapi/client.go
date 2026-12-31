// Package slackapi は通知ジョブで共通の認証・通信・送達判定を扱う。
package slackapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

var ErrRequest = errors.New("Slack APIリクエスト失敗")
var ErrUncertain = errors.New("Slack投稿結果不明")

type Client struct {
	Token, Channel    string
	HTTP              *http.Client
	Timeout           time.Duration
	AuthGET, Retry429 bool
}

func (c Client) Request(ctx context.Context, endpoint string, q url.Values, body, out any) error {
	method := http.MethodGet
	failure := ErrRequest
	var data []byte
	switch endpoint {
	case "auth.test":
		if !c.AuthGET {
			method = http.MethodPost
		}
	case "conversations.info", "conversations.replies", "conversations.members":
		if q == nil {
			q = url.Values{}
		}
		q.Set("channel", c.Channel)
	case "chat.postMessage":
		method, failure = http.MethodPost, ErrUncertain
		var err error
		if data, err = json.Marshal(body); err != nil {
			return ErrRequest
		}
	default:
		return ErrRequest
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://slack.com/api/"+endpoint, bytes.NewReader(data))
	if err != nil || ctx.Err() != nil {
		return ErrRequest
	}
	req.URL.RawQuery = q.Encode()
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if len(data) > 0 {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	client := http.Client{Timeout: c.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if c.HTTP != nil {
		client.Transport = c.HTTP.Transport
		if c.HTTP.Timeout > 0 && c.HTTP.Timeout < client.Timeout {
			client.Timeout = c.HTTP.Timeout
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return failure
	}
	// 明示的な拒否に限り、呼び出し側が許可した場合だけ一度再試行する。
	if c.Retry429 && endpoint == "chat.postMessage" && resp.StatusCode == http.StatusTooManyRequests {
		resp.Body.Close()
		values := resp.Header.Values("Retry-After")
		if len(values) != 1 {
			return ErrRequest
		}
		seconds, err := strconv.Atoi(values[0])
		if err != nil || seconds < 1 || seconds > 15 || strconv.Itoa(seconds) != values[0] {
			return ErrRequest
		}
		select {
		case <-ctx.Done():
			return ErrRequest
		case <-time.After(time.Duration(seconds) * time.Second):
		}
		if ctx.Err() != nil {
			return ErrRequest
		}
		retry := req.Clone(ctx)
		retry.Body = io.NopCloser(bytes.NewReader(data))
		resp, err = client.Do(retry)
		if err != nil {
			return ErrRequest
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return ErrRequest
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
			return ErrRequest
		default:
			return failure
		}
	}
	if status.Code != "" || json.Unmarshal(b, out) != nil {
		return failure
	}
	return nil
}
