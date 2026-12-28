package slackbot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/triax/hub/server/recruit"
)

// Drive the real Slack SDK over a memory-only transport. Unhandled API methods
// fail immediately; no default transport, client credentials or sockets.
type prodWorkerTransport func(string, url.Values) map[string]any

func (f prodWorkerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.ParseForm(); err != nil {
		return nil, err
	}
	response := f(strings.TrimPrefix(req.URL.Path, "/api/"), req.Form)
	if response == nil {
		return nil, fmt.Errorf("unexpected Slack method %s", req.URL.Path)
	}
	data, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}
func prodWorkerClient(transport prodWorkerTransport) prodSlack {
	return prodSlack{api: slack.New("synthetic", slack.OptionHTTPClient(&http.Client{Transport: transport})), team: "T01", channel: "C01", sheet: "test_sheet", roles: []string{"C01", "G02", "C03", "C04"}}
}

func TestProdWorkerRoles(t *testing.T) {
	got, err := productionRoles("C01", "G02, C03,C01 , C04")
	if err != nil || !slices.Equal(got, []string{"C01", "G02", "C03", "C04"}) {
		t.Fatalf("invalid source order: %v, %v", got, err)
	}
	for _, roles := range []string{"C01,C01,C03,C04", "C01,C02,C03", "C02,C03,C04,C05", "C01,D02,C03,C04", "C01,C02,C03,C04,", "C01,C02,C03,C04,C05"} {
		if _, err := productionRoles("C01", roles); !errors.Is(err, recruit.ErrInvalid) {
			t.Errorf("accepted invalid channel set %q", roles)
		}
	}
}

func TestProdWorkerAllowed(t *testing.T) {
	for _, test := range []struct {
		name       string
		want, fail bool
	}{
		{"member", true, false}, {"second page", true, false}, {"other role only", false, false}, {"no memberships", false, false},
		{"missing scope", false, true}, {"repeated cursor", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := prodWorkerClient(func(method string, v url.Values) map[string]any {
				calls++
				if method != "conversations.members" || v.Get("limit") != "200" || calls > 3 {
					t.Fatalf("unexpected lookup %s", method)
				}
				if test.name == "missing scope" {
					return map[string]any{"ok": false, "error": "missing_scope"}
				}
				members := []string{"U02"}
				next := ""
				switch test.name {
				case "member":
					members = append(members, "U01")
				case "second page":
					if calls == 1 {
						next = "page2"
					} else {
						if v.Get("cursor") != "page2" {
							t.Fatal("lost member cursor")
						}
						members = append(members, "U01")
					}
				case "other role only":
					if v.Get("channel") != "C01" {
						members = append(members, "U01")
					}
				case "repeated cursor":
					next = "stuck"
				}
				return map[string]any{"ok": true, "members": members, "response_metadata": map[string]string{"next_cursor": next}}
			})
			ok, err := client.Allowed(t.Context(), "U01")
			if ok != test.want || (err != nil) != test.fail || calls == 0 {
				t.Fatalf("allowed=%v err=%v calls=%d", ok, err, calls)
			}
			if test.name == "other role only" && calls != 1 {
				t.Fatal("looked up unrelated groups after source membership was denied")
			}
		})
	}
}

func TestProdWorkerSummaryRecovery(t *testing.T) {
	until := time.Date(2027, 2, 2, 9, 0, 0, 0, prodJST)
	d := recruit.Daily{New: 2, Practice: 1, Cards: 3, Activities: 4, Pending: 1, From: until.Add(-24 * time.Hour), Until: until}
	prior := productionSummary(recruit.Daily{Until: until.Add(-24 * time.Hour)}, "")
	delivered := ""
	posts, reads := 0, 0
	client := prodWorkerClient(func(method string, v url.Values) map[string]any {
		switch method {
		case "auth.test":
			return map[string]any{"ok": true, "team_id": "T01", "user_id": "U03"}
		case "conversations.history":
			reads++
			if v.Get("channel") != "C01" || v.Get("oldest") != strconv.FormatInt(until.Unix(), 10) || reads > 4 {
				t.Fatal("incorrect history scope")
			}
			// Neither a human copying today's summary nor the bot's prior-day summary
			// counts as a receipt for today's delivery.
			if v.Get("cursor") == "" {
				return map[string]any{"ok": true, "messages": []any{
					map[string]string{"user": "U02", "text": productionSummary(d, "")},
					map[string]string{"user": "U03", "text": prior},
				}, "response_metadata": map[string]string{"next_cursor": "page2"}}
			}
			if v.Get("cursor") != "page2" {
				t.Fatal("wrong page cursor")
			}
			return map[string]any{"ok": true, "messages": []any{map[string]string{"user": "U03", "text": delivered}}}
		case "chat.postMessage":
			posts++
			delivered = v.Get("text")
			if v.Get("channel") != "C01" || !strings.Contains(delivered, "/d/test_sheet/edit") || !strings.Contains(delivered, "活動履歴 4件") || v.Get("unfurl_links") != "false" || v.Get("unfurl_media") != "false" {
				t.Errorf("unexpected daily post %v", v)
			}
			return map[string]any{"ok": true, "channel": "C01", "ts": "1801526400.000010"}
		}
		return nil
	})
	if err := client.Summary(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	// Lost completion checkpoint; counts changed meanwhile. The bot's original
	// post still represents this reporting window and must not be repeated.
	d.Activities++
	if err := client.Summary(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	if posts != 1 || reads != 4 {
		t.Fatalf("daily posted %d times, read %d pages", posts, reads)
	}
}

func TestProdWorkerSummaryUnverified(t *testing.T) {
	for _, condition := range []string{"auth error", "team mismatch", "unknown bot", "history error", "cursor loop", "post error"} {
		t.Run(condition, func(t *testing.T) {
			posts, reads := 0, 0
			client := prodWorkerClient(func(method string, v url.Values) map[string]any {
				switch method {
				case "auth.test":
					if condition == "auth error" {
						return map[string]any{"ok": false, "error": "invalid_auth"}
					}
					response := map[string]any{"ok": true, "user_id": "U03", "team_id": "T01"}
					if condition == "team mismatch" {
						response["team_id"] = "T02"
					}
					if condition == "unknown bot" {
						response["user_id"] = ""
					}
					return response
				case "conversations.history":
					reads++
					if reads > 2 {
						t.Fatal("unbounded pagination")
					}
					if condition == "cursor loop" {
						return map[string]any{"ok": true, "response_metadata": map[string]string{"next_cursor": "stuck"}}
					}
					if condition == "post error" {
						return map[string]any{"ok": true}
					}
					return map[string]any{"ok": false, "error": "not_in_channel"}
				case "chat.postMessage":
					posts++
					return map[string]any{"ok": false, "error": "not_in_channel"}
				}
				return nil
			})
			if err := client.Summary(t.Context(), recruit.Daily{Until: time.Unix(1801526400, 0)}); err == nil {
				t.Fatal("unverified summary marked as delivered")
			}
			if condition == "post error" && posts != 1 || condition != "post error" && posts != 0 {
				t.Fatalf("unexpected posts %d", posts)
			}
			if (condition == "auth error" || condition == "team mismatch" || condition == "unknown bot") && reads != 0 {
				t.Fatal("read history without verified identity")
			}
		})
	}
}

func prodTaskRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, prodWorkerURI, strings.NewReader(body))
	req.Header.Set("X-AppEngine-QueueName", "trial")
	req.Header.Set("X-AppEngine-TaskName", "synthetic-job")
	return req
}
func TestProdWorkerRejectBeforeAccess(t *testing.T) {
	m := prodWorkerClient(func(string, url.Values) map[string]any { t.Fatal("unexpected Slack access"); return nil })
	w := &prodWorker{slack: m, queue: "trial", service: prodRun{team: m.team, channel: m.channel}}
	missingName := prodTaskRequest("{}")
	missingName.Header.Del("X-AppEngine-TaskName")
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, prodWorkerURI, nil),
		httptest.NewRequest(http.MethodGet, "/tasks/recruit/daily", nil),
		httptest.NewRequest(http.MethodGet, "/not-a-task", nil),
		missingName,
	} {
		out := httptest.NewRecorder()
		w.ServeHTTP(out, req)
		if out.Code != 404 {
			t.Errorf("accepted public request %s, status %d", req.URL.Path, out.Code)
		}
	}
	wrongQueue := prodTaskRequest("{}")
	wrongQueue.Header.Set("X-AppEngine-QueueName", "other")
	out := httptest.NewRecorder()
	w.ServeHTTP(out, wrongQueue)
	if out.Code != 404 {
		t.Fatal("wrong task queue allowed")
	}
	for _, body := range []string{"{", `{"Team":"T01","Channel":"C02"}`, `{"Team":"T02","Channel":"C01"}`, `{"Team":"T01","Channel":"C01","ignored":1}`, `{"Team":"T01","Channel":"C01"}{}`, `{"Team":"T01","Channel":"C01","Text":"` + strings.Repeat("x", 300001) + `"}`} {
		out := httptest.NewRecorder()
		w.ServeHTTP(out, prodTaskRequest(body))
		if out.Code != 400 {
			t.Errorf("invalid body (size %d) status %d", len(body), out.Code)
		}
	}
}

func TestProdWorkerPrivateChannelRequired(t *testing.T) {
	for _, condition := range []string{"public", "shared externally", "removed", "wrong channel", "access denied"} {
		t.Run(condition, func(t *testing.T) {
			calls := 0
			m := prodWorkerClient(func(method string, v url.Values) map[string]any {
				if method != "conversations.info" || v.Get("channel") != "C01" {
					t.Fatalf("unexpected lookup %q", method)
				}
				calls++
				ch := map[string]any{"id": "C01", "is_private": true, "is_member": true}
				switch condition {
				case "public":
					ch["is_private"] = false
				case "shared externally":
					ch["is_ext_shared"] = true
				case "removed":
					ch["is_member"] = false
				case "wrong channel":
					ch["id"] = "C02"
				case "access denied":
					return map[string]any{"ok": false, "error": "channel_not_found"}
				}
				return map[string]any{"ok": true, "channel": ch}
			})
			// A nil store documents the ordering invariant: privacy before Sheets.
			w := &prodWorker{slack: m, queue: "trial", service: prodRun{team: m.team, channel: m.channel}}
			daily := queuedDailyRequest(t, prodJob{Team: m.team, Channel: m.channel, Daily: time.Now().UTC().Format(time.DateOnly)})
			for _, req := range []*http.Request{prodTaskRequest(`{"Team":"T01","Channel":"C01","User":"U01","TS":"1801526400.000001","Text":"synthetic"}`), daily} {
				out := httptest.NewRecorder()
				w.ServeHTTP(out, req)
				if out.Code != 503 {
					t.Fatalf("unsafe channel status %d", out.Code)
				}
			}
			if calls != 2 {
				t.Fatal("privacy check skipped")
			}
		})
	}
}

func TestProdWorkerSlackReviewThread(t *testing.T) {
	const root = "1801526400.000001"
	const follow = "1801526401.000002"
	const question = "1801526402.000003"
	const link = "https://example.slack.com/archives/C01/p1801526401000002"
	calls := []string{}
	client := prodWorkerClient(func(method string, v url.Values) map[string]any {
		calls = append(calls, method)
		if v.Get("channel") != "C01" {
			t.Fatalf("message escaped the source channel: %s", method)
		}
		switch method {
		case "chat.getPermalink":
			if v.Get("message_ts") != follow {
				t.Fatal("took a link to the parent instead of the actual evidence")
			}
			return map[string]any{"ok": true, "channel": "C01", "permalink": link}
		case "chat.postMessage":
			if v.Get("thread_ts") != root || strings.Contains(v.Get("text"), "架空") || !strings.Contains(v.Get("blocks"), "recruitprod_") || !strings.Contains(v.Get("blocks"), link) || v.Get("unfurl_links") != "false" || v.Get("unfurl_media") != "false" {
				t.Fatal("wrong review thread, blocks, or unsafe push notification")
			}
			return map[string]any{"ok": true, "channel": "C01", "ts": question}
		case "chat.update":
			if v.Get("ts") != question || strings.Contains(v.Get("blocks"), "recruitprod_") || !strings.Contains(v.Get("blocks"), "確認終了") {
				t.Fatal("wrong review closed or actions left active")
			}
			return map[string]any{"ok": true, "channel": "C01", "ts": question, "text": "確認終了"}
		}
		return nil
	})
	q := prodBlockFixture()
	q.Source = recruit.Source{TS: follow, ThreadTS: root, Channel: "C01", Team: "T01", User: "U01"}
	var err error
	q.Source.URL, err = client.Permalink(t.Context(), follow)
	if err != nil || q.Source.URL != link {
		t.Fatal("actual evidence not linked", err)
	}
	ts, err := client.Ask(t.Context(), q)
	if err != nil || ts != question {
		t.Fatal("ask failed", err)
	}
	if err = client.Close(t.Context(), ts, "確認終了"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"chat.getPermalink", "chat.postMessage", "chat.update"}) {
		t.Fatalf("unexpected review API calls %v", calls)
	}
}

func TestProdWorkerSlackReviewReceipts(t *testing.T) {
	for _, receipt := range []map[string]any{
		{"ok": true, "channel": "C02", "ts": "1801526400.000001"},
		{"ok": true, "channel": "C01", "ts": "abc"},
		{"ok": false, "error": "channel_not_found"},
	} {
		client := prodWorkerClient(func(method string, _ url.Values) map[string]any {
			if method != "chat.postMessage" {
				t.Fatal(method)
			}
			return receipt
		})
		q := prodBlockFixture()
		q.Source.Channel = "C01"
		if ts, err := client.Ask(t.Context(), q); err == nil || ts != "" {
			t.Fatal("accepted invalid receipt")
		}
	}
}
