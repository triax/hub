package slackbot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/triax/hub/server/recruit"
)

// Slack SDK の実際のリクエストを検査する。外部にも localhost にも接続しない。
type recruitTransport struct {
	mu                              sync.Mutex
	public, mismatch, missingParent bool
	calls                           int
	posts                           []url.Values
	updates                         int
}

func (h *recruitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	res := map[string]any{"ok": true}
	ch := r.Form.Get("channel")
	switch strings.TrimPrefix(r.URL.Path, "/api/") {
	case "chat.getPermalink":
		res["permalink"] = "https://example.slack.com/archives/" + ch + "/p" + strings.ReplaceAll(r.Form.Get("message_ts"), ".", "")
	case "conversations.history":
		if !h.missingParent {
			res["messages"] = []any{map[string]any{"ts": r.Form.Get("latest"), "user": "U01", "text": "青葉大の青木直さんについて"}}
		}
	case "conversations.info":
		res["channel"] = map[string]any{"id": ch, "name": "demo_recruit", "is_private": !h.public}
	case "conversations.members":
		members := []string{"U01", "U02"}
		if h.mismatch && ch == "C01" {
			members = []string{"U02"}
		}
		res["members"] = members
	case "chat.postMessage":
		h.posts = append(h.posts, r.Form)
		res["channel"] = ch
		res["ts"] = fmt.Sprintf("1700001000.%06d", len(h.posts))
	case "chat.update":
		h.updates++
		res["channel"] = ch
		res["ts"] = r.Form.Get("ts")
	default:
		return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
	}
	data, err := json.Marshal(res)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(data)))}, err
}

func recruitTestBridge(t *testing.T, facts ...recruit.Fact) (Bot, *recruitTransport, *recruit.Memory, *fakeChatGPT) {
	t.Helper()
	h := &recruitTransport{}
	client := slack.New("dummy", slack.OptionHTTPClient(&http.Client{Transport: h}))
	store := recruit.NewMemory(recruit.Player{ID: "ST-1", Name: "青木直", University: "青葉大", Category: "学生", Owner: "田中", Progress: "返信待ち"})
	gpt := &fakeChatGPT{}
	for _, f := range facts {
		gpt.replies = append(gpt.replies, recruitModelReply(t, f))
	}
	bot := Bot{ChatGPT: gpt, VerificationToken: "legacy"}
	engine := recruit.NewEngine(store, bot, "U02", map[string]string{"田中": "U01"})
	b, err := NewRecruitBridge(engine, client, "T01", "C02", "test-secret", []string{"C01", "C02", "C03", "C04"})
	if err != nil {
		t.Fatal(err)
	}
	bot.Recruit = b
	return bot, h, store, gpt
}

func recruitEvent(text string) Payload {
	p := Payload{Event: map[string]any{"type": "message", "channel": "C01", "ts": "1700000001.000023", "text": text, "user": "U01"}}
	p.TeamID, p.Type, p.Token = "T01", "event_callback", "legacy"
	return p
}

func recruitSigned(path, body string, age time.Duration) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if path == "/slack/shortcuts" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	ts := strconv.FormatInt(time.Now().Add(-age).Unix(), 10)
	r.Header.Set("X-Slack-Request-Timestamp", ts)
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte("v0:" + ts + ":" + body))
	r.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	return r
}

func TestRecruitBridgeSignedRoundTrip(t *testing.T) {
	const text = "青木直さんからLINEで質問が届きました"
	bot, h, store, _ := recruitTestBridge(t, recruit.Fact{Name: "青木直", FullName: true, Contact: "LINE", Current: true, Progress: "要返信", Quote: text})
	jsonEvent, _ := json.Marshal(recruitEvent(text))
	for _, age := range []time.Duration{0, 10 * time.Minute} {
		r := recruitSigned("/slack/events", string(jsonEvent), age)
		if age == 0 {
			r.Header.Set("X-Slack-Signature", "v0=01")
		}
		w := httptest.NewRecorder()
		bot.Webhook(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("signature failure status %d", w.Code)
		}
	}
	if h.calls != 0 {
		t.Fatal("unsigned event delivered")
	}
	w := httptest.NewRecorder()
	bot.Webhook(w, recruitSigned("/slack/events", string(jsonEvent), 0))
	if w.Code != http.StatusAccepted {
		t.Fatal(w.Code)
	}
	const ts = "1700001000.000001"
	var id any
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
		if id, _ = bot.Recruit.posted.Load(ts); id != nil {
			break
		}
	}
	if id == nil {
		t.Fatal("no approval posted")
	}
	h.mu.Lock()
	post := h.posts[0]
	h.mu.Unlock()
	if post.Get("channel") != "C02" || !strings.Contains(post.Get("blocks"), "/archives/C01/p1700000001000023") || !strings.Contains(post.Get("blocks"), "recruit:"+id.(string)) {
		t.Fatal(post.Get("blocks"))
	}
	rows, _ := store.List(t.Context())
	if rows[0].Progress != "返信待ち" || rows[0].Contact != "LINE" || !strings.Contains(rows[0].Notes, "/archives/C01/") {
		t.Fatal(rows)
	}
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions, Container: slack.Container{MessageTs: ts}}
	cb.User.ID, cb.Team.ID, cb.Channel.ID = "U02", "T01", "C02"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{Type: "button", ActionID: "recruit:0", BlockID: "recruit:" + id.(string), Value: "approve"}}
	if err := bot.Recruit.decide(t.Context(), cb); !errors.Is(err, recruit.ErrDenied) {
		t.Fatal("wrong actor allowed")
	}
	cb.User.ID = "U01"
	cb.Channel.ID = "C03"
	if err := bot.Recruit.decide(t.Context(), cb); !errors.Is(err, recruit.ErrDenied) {
		t.Fatal("wrong channel allowed")
	}
	cb.Channel.ID = "C02"
	cb.Team.ID = "T02"
	if err := bot.Recruit.decide(t.Context(), cb); !errors.Is(err, recruit.ErrDenied) {
		t.Fatal("wrong team allowed")
	}
	cb.Team.ID = "T01"
	data, _ := json.Marshal(cb)
	body := url.Values{"payload": {string(data)}}.Encode()
	for _, enabled := range []bool{false, true} {
		testBot := bot
		if !enabled {
			testBot.Recruit = nil
		}
		w := httptest.NewRecorder()
		r := recruitSigned("/slack/shortcuts", body, 0)
		if enabled {
			r.Header.Set("X-Slack-Signature", "v0=1234")
		}
		testBot.Shortcuts(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("accepted unverified click: %v", w.Code)
		}
	}
	w = httptest.NewRecorder()
	bot.Shortcuts(w, recruitSigned("/slack/shortcuts", body, 0))
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
		h.mu.Lock()
		done := h.updates > 0
		h.mu.Unlock()
		if done {
			break
		}
	}
	rows, _ = store.List(t.Context())
	if rows[0].Progress != "要返信" {
		t.Fatal("signed action failed", rows)
	}
	if err := bot.Recruit.decide(t.Context(), cb); !errors.Is(err, recruit.ErrExpired) {
		t.Fatal("replay accepted")
	}
}

func TestRecruitBridgeFilteringAndAccess(t *testing.T) {
	ctx := context.Background()
	bot, h, _, gpt := recruitTestBridge(t)
	for k, v := range map[string]string{"bot_id": "B123", "subtype": "message_changed", "channel": "C05", "user": "USLACKBOT", "channel_type": "im", "app_id": "A12", "workflow_id": "W00"} {
		p := recruitEvent("ignored")
		p.Event[k] = v
		if err := bot.Recruit.receive(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	p := recruitEvent("ignored")
	p.TeamID = "TOUTSIDE"
	if err := bot.Recruit.receive(ctx, p); err != nil || h.calls != 0 {
		t.Fatal("unexpected request")
	}
	h.missingParent = true
	p = recruitEvent("返信")
	p.Event["thread_ts"] = "1700000000.000000"
	if err := bot.Recruit.receive(ctx, p); err != nil || len(gpt.requests) != 0 {
		t.Fatal("missing parent reached AI")
	}
	const msg = "青木直さん、入部済み"
	for _, public := range []bool{true, false} {
		b, h, _, _ := recruitTestBridge(t, recruit.Fact{Name: "青木直", FullName: true, Progress: "入部済み", Quote: msg})
		h.public, h.mismatch = public, !public
		if err := b.Recruit.receive(ctx, recruitEvent(msg)); !errors.Is(err, recruit.ErrDenied) || len(h.posts) != 0 {
			t.Fatal("leaked to review", err)
		}
	}
}

func TestRecruitBridgeClarification(t *testing.T) {
	const text = "練習に参加しました"
	b, h, store, model := recruitTestBridge(t, recruit.Fact{Quote: text, Question: "どの選手ですか？"}, recruit.Fact{Name: "青木直", FullName: true, Quote: text, Progress: "練習参加済み"})
	p := recruitEvent(text)
	p.Event["thread_ts"] = "1700000000.000001"
	if err := b.Recruit.receive(t.Context(), p); err != nil || len(h.posts) != 1 || !strings.Contains(model.requests[0].User, "青葉大の青木直さん") {
		t.Fatal("missing question", err)
	}
	answer := recruitEvent("青木直さんです。")
	answer.Event["channel"] = "C02"
	answer.Event["thread_ts"] = "1700001000.000001"
	if err := b.Recruit.receive(t.Context(), answer); err != nil || len(model.requests) != 1 {
		t.Fatal("unauthorized answer")
	}
	answer.Event["user"] = "U02"
	if err := b.Recruit.receive(t.Context(), answer); err != nil || len(h.posts) != 2 || !strings.Contains(model.requests[1].User, "青木直さんです。") {
		t.Fatal("no follow-up", err)
	}
	rows, _ := store.List(t.Context())
	if rows[0].Progress != "返信待ち" || !strings.Contains(rows[0].Notes, "/archives/C01/p1700000001000023") || !strings.Contains(rows[0].Notes, "Slack #demo_recruit") || !strings.Contains(rows[0].Notes, "/archives/C02/p1700000001000023") {
		t.Fatal("reply lost or approved directly", rows)
	}
}

func TestRecruitUnmonitoredPrivateChannel(t *testing.T) {
	bot, _, _, _ := recruitTestBridge(t)
	s := recruitEvent("テスト")
	s.Event["channel_type"] = "group"
	s.Event["channel"] = "COTHER"
	raw, _ := json.Marshal(s)
	w := httptest.NewRecorder()
	bot.Webhook(w, recruitSigned("/slack/events", string(raw), 0))
	if w.Code != http.StatusOK {
		t.Fatalf("private post must not be queued for translation: %d", w.Code)
	}
}
