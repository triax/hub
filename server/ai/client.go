// Package ai は通知用の OpenAI 接続を提供する。
package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// 送信先を固定し、外部応答はSDKがエラーを解析する前に制限する。
func NotificationClient(key string, injected *http.Client) openai.Client {
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if injected != nil {
		client.Transport, client.Timeout = injected.Transport, injected.Timeout
	}
	return openai.NewClient(option.WithAPIKey(key), option.WithBaseURL("https://api.openai.com/v1/"), option.WithMaxRetries(0),
		option.WithHTTPClient(client), option.WithMiddleware(bounded))
}

func bounded(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err != nil {
		return nil, errors.New("AI接続失敗")
	}
	defer res.Body.Close()
	const max = 64 << 10
	data, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil || res.StatusCode != http.StatusOK || len(data) > max || !json.Valid(data) {
		return nil, errors.New("AI応答不正")
	}
	res.Body = io.NopCloser(bytes.NewReader(data))
	return res, nil
}
