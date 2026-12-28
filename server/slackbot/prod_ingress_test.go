package slackbot

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

func prodIngressFixture() (Bot, *fakeEnqueuer) {
	q := newFakeEnqueuer()
	return Bot{VerificationToken: "legacy", SlackAPI: newFakeSlackAPI(), production: &prodIngress{team: "T01", channel: "C01", secret: "test-secret", queue: q}}, q
}

func prodEventFixture() Payload {
	p := recruitEvent("架空選手の練習参加予定です。")
	p.Event["channel_type"] = "group"
	p.Event["user_profile"] = map[string]any{"display_name": "synthetic-profile"}
	return p
}

func prodPostFixture(t *testing.T, p Payload) *http.Request {
	t.Helper()
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	req := recruitSigned("/slack/events", string(body), 0)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestProductionIngressSignedRetry(t *testing.T) {
	bot, q := prodIngressFixture()
	event := prodEventFixture()
	// The same name lets the queue collapse retries, even if our first response was lost.
	for _, n := range []string{"", "1"} {
		w := httptest.NewRecorder()
		req := prodPostFixture(t, event)
		if n != "" {
			req.Header.Set("X-Slack-Retry-Num", n)
		}
		bot.Webhook(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("retry %q status %d", n, w.Code)
		}
	}
	if q.count() != 2 || q.names[0] != q.names[1] || !strings.HasPrefix(q.names[0], "recruit-") || q.bodies[0] != q.bodies[1] || q.uris[0] != "/tasks/recruit/ingest" {
		t.Fatalf("unstable delivery %v", q.names)
	}
	var job prodJob
	if err := json.Unmarshal([]byte(q.bodies[0]), &job); err != nil {
		t.Fatal(err)
	}
	want := prodJob{Team: "T01", Channel: "C01", User: "U01", TS: "1700000001.000023", Text: "架空選手の練習参加予定です。"}
	if job != want || strings.Contains(q.bodies[0], "legacy") || strings.Contains(q.bodies[0], "synthetic-profile") {
		t.Fatalf("incorrect forwarded fields: %+v", job)
	}
	event.Event["ts"] = "1700000002.000001"
	event.Event["thread_ts"] = job.TS
	event.Event["subtype"] = "thread_broadcast"
	event.Event["text"] = "  来週練習に参加します。\n場所は確認中です。  "
	w := httptest.NewRecorder()
	bot.Webhook(w, prodPostFixture(t, event))
	if w.Code != http.StatusOK || q.count() != 3 || q.names[2] == q.names[0] {
		t.Fatal("reply did not get its own job")
	}
	var reply prodJob
	if err := json.Unmarshal([]byte(q.bodies[2]), &reply); err != nil || reply.Thread != job.TS || reply.TS != "1700000002.000001" || reply.Text != "来週練習に参加します。\n場所は確認中です。" {
		t.Fatalf("thread context lost: %+v", reply)
	}
}

func TestProductionIngressFilters(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		value     any
		code      int
	}{
		{"another group", "channel", "C02", 200},
		{"public", "channel_type", "channel", 200},
		{"dm", "channel_type", "im", 200},
		{"group dm", "channel_type", "mpim", 200},
		{"bot", "bot_id", "B000", 200},
		{"bot profile", "bot_profile", map[string]string{}, 200},
		{"slackbot", "user", "USLACKBOT", 200},
		{"app", "app_id", "A000", 200},
		{"workflow", "workflow_id", "W000", 200},
		{"missing user", "user", "", 200},
		{"bad user", "user", "fake", 403},
		{"edit", "edited", map[string]string{"user": "U01"}, 200},
		{"change", "subtype", "message_changed", 200},
		{"deletion", "subtype", "message_deleted", 200},
		{"thread in future", "thread_ts", "1700000002.000001", 200},
		{"bad thread", "thread_ts", "999", 200},
		{"bad timestamp", "ts", "1700000001", 200},
		{"empty", "text", "   ", 200},
		{"chatter", "text", "ありがとう", 200},
		{"logistics", "text", "集合時間を教えてください", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bot, q := prodIngressFixture()
			p := prodEventFixture()
			p.Event[tc.key] = tc.value
			w := httptest.NewRecorder()
			bot.Webhook(w, prodPostFixture(t, p))
			if w.Code != tc.code || q.count() != 0 {
				t.Fatalf("HTTP %d, queued %d", w.Code, q.count())
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*Payload)
		code   int
	}{
		{"workspace", func(p *Payload) { p.TeamID = "T02" }, 403},
		{"external", func(p *Payload) { p.IsExtSharedChannel = true }, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bot, q := prodIngressFixture()
			p := prodEventFixture()
			tc.change(&p)
			w := httptest.NewRecorder()
			bot.Webhook(w, prodPostFixture(t, p))
			if w.Code != tc.code || q.count() != 0 {
				t.Fatalf("HTTP %d, queued %d", w.Code, q.count())
			}
		})
	}
}

func TestProductionIngressSignedOnly(t *testing.T) {
	bot, q := prodIngressFixture()
	p := prodEventFixture()
	for _, test := range []string{"unsigned", "unsigned retry", "tampered", "expired", "wrong method"} {
		req := prodPostFixture(t, p)
		switch test {
		case "unsigned", "unsigned retry":
			req.Header.Del("X-Slack-Signature")
			if test == "unsigned retry" {
				req.Header.Set("X-Slack-Retry-Num", "1")
			}
		case "tampered":
			req.Header.Set("X-Slack-Signature", "v0=bad")
		case "expired":
			b, _ := json.Marshal(p)
			req = recruitSigned("/slack/events", string(b), 10*time.Minute)
		case "wrong method":
			req.Method = http.MethodGet
		}
		w := httptest.NewRecorder()
		bot.Webhook(w, req)
		if w.Code != http.StatusUnauthorized || q.count() != 0 {
			t.Fatalf("%s: HTTP %d, queued %d", test, w.Code, q.count())
		}
	}
	w := httptest.NewRecorder()
	bot.Webhook(w, recruitSigned("/slack/events", "{", 0))
	if w.Code != http.StatusBadRequest || q.count() != 0 {
		t.Fatal("malformed event accepted")
	}
}

func TestProductionIngressTransientFailure(t *testing.T) {
	bot, q := prodIngressFixture()
	p := prodEventFixture()
	q.err = errors.New("synthetic internal queue error")
	w := httptest.NewRecorder()
	bot.Webhook(w, prodPostFixture(t, p))
	if w.Code != http.StatusServiceUnavailable || q.count() != 1 || strings.Contains(w.Body.String(), q.err.Error()) {
		t.Fatalf("failure HTTP %d, queued %d", w.Code, q.count())
	}
	q.err = nil
	req := prodPostFixture(t, p)
	req.Header.Set("X-Slack-Retry-Num", "1")
	w = httptest.NewRecorder()
	bot.Webhook(w, req)
	if w.Code != http.StatusOK || q.count() != 2 || q.names[0] != q.names[1] {
		t.Fatalf("retry failed %d, %v", w.Code, q.names)
	}
}

func TestProductionIngressInteractionRouting(t *testing.T) {
	// Exercise Shortcuts, not just the parser. A malformed recruitment button
	// should never reach the legacy equipment callback.
	for _, tc := range []struct {
		name string
		code int
	}{
		{"valid", 200}, {"mixed actions", 400}, {"bad prefix", 400}, {"bad value", 400},
		{"bad timestamp", 400}, {"wrong container", 400}, {"wrong workspace", 403},
		{"wrong channel", 403}, {"duplicate payload", 401}, {"query only", 401},
		{"unsigned", 401}, {"disabled", 401}, {"unavailable", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bot, q := prodIngressFixture()
			msgTS := "1700000001.000043"
			cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions, Token: "legacy-test", Container: slack.Container{ChannelID: "C01", MessageTs: msgTS}}
			cb.User.ID, cb.Team.ID, cb.Channel.ID = "U01", "T01", "C01"
			a := &slack.BlockAction{Type: "button", BlockID: "recruitprod_rev1", ActionID: "recruitprod_rev1:ST-1", Value: "ST-1"}
			cb.ActionCallback.BlockActions = []*slack.BlockAction{a}
			switch tc.name {
			case "mixed actions":
				cb.ActionCallback.BlockActions = []*slack.BlockAction{{Type: "button", ActionID: "other"}, a}
			case "bad prefix":
				a.BlockID = "unrelated"
			case "bad value":
				a.Value = "skip"
			case "bad timestamp":
				cb.Container.MessageTs = ""
			case "wrong container":
				cb.Container.ChannelID = "C02"
			case "wrong workspace":
				cb.Team.ID = "T02"
			case "wrong channel":
				cb.Container.ChannelID = "C02"
				cb.Channel.ID = "C02"
			case "disabled":
				bot.production = nil
			case "unavailable":
				q.err = errors.New("test queue unavailable")
			}
			data, err := json.Marshal(cb)
			if err != nil {
				t.Fatal(err)
			}
			body := url.Values{"payload": {string(data)}}.Encode()
			if tc.name == "duplicate payload" {
				body = body + "&" + body
			}
			req := recruitSigned("/slack/shortcuts", body, 0)
			if tc.name == "query only" {
				req = recruitSigned("/slack/shortcuts", "", 0)
				req.URL.RawQuery = body
			}
			if tc.name == "unsigned" {
				req.Header.Del("X-Slack-Signature")
			}
			w := httptest.NewRecorder()
			bot.Shortcuts(w, req)
			if w.Code != tc.code {
				t.Fatalf("HTTP %d expected %d", w.Code, tc.code)
			}
			if tc.name != "valid" && tc.name != "unavailable" {
				if q.count() != 0 {
					t.Fatal("invalid button routed")
				}
				return
			}
			if q.count() != 1 {
				t.Fatalf("expected single enqueue, got %d", q.count())
			}
			var j prodJob
			want := prodJob{User: "U01", Channel: "C01", Team: "T01", MessageTS: msgTS, ReviewID: "rev1", Choice: "ST-1"}
			if err := json.Unmarshal([]byte(q.bodies[0]), &j); err != nil || j != want {
				t.Fatalf("wrong callback job %+v", j)
			}
		})
	}
}
