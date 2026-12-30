package recruitreminder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type slackTestTransport func(*http.Request) (*http.Response, error)

func (fn slackTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

const (
	mockAuth     = `{"ok":true,"team_id":"T00000001","user_id":"U00000001","bot_id":"B00000001"}`
	mockInfo     = `{"ok":true,"channel":{"id":"C00000001","name":"test-room","is_member":true}}`
	mockTS       = "1800000000.000001"
	mockThreadTS = "1800000000.000002"
	mockSent     = `{"ok":true,"channel":"C00000001","ts":"1800000000.000001","message":{"user":"U00000001","ts":"1800000000.000001"}}`
	mockReply    = `{"ok":true,"channel":"C00000001","ts":"1800000000.000002","message":{"user":"U00000001","ts":"1800000000.000002","thread_ts":"1800000000.000001"}}`
)

func mockSlackResponse(body string) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}
func slackAdapter(t *testing.T, fn slackTestTransport) Slack {
	t.Helper()
	s := Slack{Token: "fake-secret", Team: "T00000001", Channel: "C00000001", ChannelName: "test-room", BotUser: "U00000001"}
	s.HTTP = &http.Client{Transport: slackTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "slack.com" || !strings.HasPrefix(req.URL.Path, "/api/") ||
			req.Header.Get("Authorization") != "Bearer fake-secret" || strings.Contains(req.URL.RawQuery, "fake-secret") {
			t.Fatal("unexpected endpoint or authentication")
		}
		return fn(req)
	})}
	return s
}
func TestSlackPinnedMembers(t *testing.T) {
	calls := 0
	s := slackAdapter(t, func(r *http.Request) (*http.Response, error) {
		calls++
		q := r.URL.Query()
		if r.Method != "GET" || (calls > 1 && q.Get("channel") != "C00000001") {
			t.Fatal("incorrect read request")
		}
		switch r.URL.Path {
		case "/api/auth.test":
			return mockSlackResponse(mockAuth)
		case "/api/conversations.info":
			return mockSlackResponse(mockInfo)
		case "/api/conversations.members":
			if calls == 3 && q.Get("cursor") == "" {
				return mockSlackResponse(`{"ok":true,"members":["U00000001"],"response_metadata":{"next_cursor":"next/+=="}}`)
			}
			if calls == 4 && q.Get("cursor") == "next/+==" {
				return mockSlackResponse(`{"ok":true,"members":["U00000001","W00000002"],"response_metadata":{"next_cursor":""}}`)
			}
		}
		t.Fatal("unexpected API request")
		return nil, nil
	})
	got, err := s.Members(context.Background())
	if err != nil || calls != 4 || !maps.Equal(got, map[string]bool{"U00000001": true, "W00000002": true}) {
		t.Fatalf("calls=%d members=%v err=%v", calls, got, err)
	}
}

func TestSlackRejectsWrongDestinationAndIncompleteMembers(t *testing.T) {
	next := `{"ok":true,"members":["U00000002"],"response_metadata":{"next_cursor":"repeat"}}`
	cases := map[string][]string{
		"team":         {strings.Replace(mockAuth, "T00000001", "T00000002", 1)},
		"user":         {strings.Replace(mockAuth, "U00000001", "U00000002", 1)},
		"bot":          {strings.Replace(mockAuth, "B00000001", "", 1)},
		"channel":      {mockAuth, strings.Replace(mockInfo, "C00000001", "C00000002", 1)},
		"name":         {mockAuth, strings.Replace(mockInfo, "test-room", "other-room", 1)},
		"membership":   {mockAuth, strings.Replace(mockInfo, `"is_member":true`, `"is_member":false`, 1)},
		"missing page": {mockAuth, mockInfo, next, `{"ok":false,"error":"fake-secret"}`},
		"cursor loop":  {mockAuth, mockInfo, next, next},
		"bad member":   {mockAuth, mockInfo, `{"ok":true,"members":["U00000001","not an ID"]}`},
	}
	for _, flag := range []string{"is_archived", "is_shared", "is_ext_shared", "is_org_shared", "is_pending_ext_shared", "is_im", "is_mpim"} {
		cases[flag] = []string{mockAuth, strings.Replace(mockInfo, `"is_member":`, `"`+flag+`":true,"is_member":`, 1)}
	}
	for name, sequence := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			s := slackAdapter(t, func(r *http.Request) (*http.Response, error) {
				if calls >= len(sequence) {
					t.Fatal("continued after invalid response")
				}
				calls++
				return mockSlackResponse(sequence[calls-1])
			})
			got, err := s.Members(context.Background())
			if err == nil || got != nil || calls != len(sequence) || strings.Contains(err.Error(), "fake-secret") {
				t.Fatalf("members=%v calls=%d error=%v", got, calls, err)
			}
		})
	}
}
func TestSlackMainAndThreadPost(t *testing.T) {
	calls := 0
	s := slackAdapter(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/api/chat.postMessage" || r.URL.RawQuery != "" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			t.Fatal("wrong send request")
		}
		got := map[string]any{}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		expected := map[string]any{"text": "通知 <@U00000003>", "channel": "C00000001", "mrkdwn": true, "link_names": false, "unfurl_links": false, "unfurl_media": false, "reply_broadcast": false}
		res := mockSent
		if calls == 2 {
			expected["thread_ts"] = mockTS
			res = mockReply
		}
		if !maps.Equal(got, expected) {
			t.Fatalf("unexpected message: %#v", got)
		}
		return mockSlackResponse(res)
	})
	post := Post{Text: "通知 <@U00000003>"}
	root, err := s.Send(context.Background(), post, "")
	if root != mockTS || err != nil {
		t.Fatal(root, err)
	}
	post.Reply = true
	ts, err := s.Send(context.Background(), post, root)
	if ts != mockThreadTS || err != nil || calls != 2 {
		t.Fatal(ts, err, calls)
	}
}
func TestSlackRejectsInvalidThreadStateBeforeHTTP(t *testing.T) {
	s := slackAdapter(t, func(r *http.Request) (*http.Response, error) { t.Fatal("unexpected request"); return nil, nil })
	for _, tc := range []struct {
		post   Post
		parent string
	}{
		{Post{Text: " "}, ""}, {Post{Text: "reply", Reply: true}, ""}, {Post{Text: "reply", Reply: true}, "invalid"}, {Post{Text: "main"}, mockTS},
	} {
		if ts, err := s.Send(context.Background(), tc.post, tc.parent); err == nil || ts != "" {
			t.Fatal(ts, err)
		}
	}
}
func TestSlackNoAmbiguousRetriesOrSensitiveErrors(t *testing.T) {
	for name, body := range map[string]string{
		"misrouted":         strings.Replace(mockSent, "C00000001", "C00000002", 1),
		"wrong user":        strings.Replace(mockSent, "U00000001", "U00000002", 1),
		"inconsistent ts":   strings.Replace(mockSent, mockTS, mockThreadTS, 1),
		"malformed ts":      strings.ReplaceAll(mockSent, mockTS, "invalid"),
		"unexpected thread": mockReply,
		"missing parent":    mockSent,
		"wrong parent":      strings.Replace(mockReply, mockTS, "1800000000.000003", 1),
		"bad json":          "fake-secret",
		"Slack error":       `{"ok":false,"error":"fake-secret"}`,
		"network":           "", "redirect": "", "unavailable": "",
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			s := slackAdapter(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					t.Fatal("unconfirmed send was retried")
				}
				res, _ := mockSlackResponse(body)
				switch name {
				case "network":
					return nil, errors.New("fake-secret")
				case "redirect":
					res.StatusCode = 307
					res.Header.Set("Location", "https://redirect.invalid/fake-secret")
				case "unavailable":
					res.StatusCode = 503
					res.Header.Set("Retry-After", "1")
				}
				return res, nil
			})
			post := Post{Text: "fake-secret"}
			parent := ""
			if name == "missing parent" || name == "wrong parent" {
				post.Reply = true
				parent = mockTS
			}
			if ts, err := s.Send(context.Background(), post, parent); ts != "" || err == nil || strings.Contains(err.Error(), "fake-secret") || calls != 1 {
				t.Fatalf("ts=%q error=%v calls=%d", ts, err, calls)
			}
		})
	}
}

func TestSlackBoundedRateLimitRetry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		headers       []string
		wait          time.Duration
		again, cancel bool
	}{
		{"minimum", []string{"1"}, time.Second, false, false},
		{"maximum", []string{"15"}, 15 * time.Second, false, false},
		{"still limited", []string{"3"}, 3 * time.Second, true, false},
		{"canceled", []string{"15"}, time.Second, false, true},
		{"missing", nil, 0, false, false},
		{"zero", []string{"0"}, 0, false, false},
		{"negative", []string{"-1"}, 0, false, false},
		{"over limit", []string{"16"}, 0, false, false},
		{"malformed", []string{"1s"}, 0, false, false},
		{"conflicting", []string{"1", "2"}, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx := context.Background()
				if tc.cancel {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				calls := 0
				var original string
				s := slackAdapter(t, func(r *http.Request) (*http.Response, error) {
					calls++
					data, err := io.ReadAll(r.Body)
					if err != nil || len(data) == 0 || r.Method != "POST" || r.URL.Path != "/api/chat.postMessage" {
						t.Fatal("invalid send request")
					}
					if calls == 1 {
						original = string(data)
					} else if calls > 2 || string(data) != original || tc.cancel || tc.wait == 0 {
						t.Fatal("unexpected retry or changed payload")
					}
					if calls == 2 && !tc.again {
						return mockSlackResponse(mockReply)
					}
					res, _ := mockSlackResponse("fake-secret")
					res.StatusCode = http.StatusTooManyRequests
					for _, v := range tc.headers {
						res.Header.Add("Retry-After", v)
					}
					return res, nil
				})
				ts, err := s.Send(ctx, Post{Text: "通知", Reply: true}, mockTS)
				wantCalls := 1
				if !tc.cancel && tc.wait > 0 {
					wantCalls = 2
				}
				if calls != wantCalls || time.Since(start) != tc.wait {
					t.Fatalf("calls=%d elapsed=%s", calls, time.Since(start))
				}
				if wantCalls == 2 && !tc.again {
					if err != nil || ts != mockThreadTS {
						t.Fatal(ts, err)
					}
				} else if ts != "" || !errors.Is(err, errSlackDelivery) {
					t.Fatal(ts, err)
				}
			})
		})
	}
}
