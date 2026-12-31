package instagramdm

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEnvironmentBoundary(t *testing.T) {
	const raw = `{"team":"T00000001","channel":"C00000001","channel_name":"private-testing","bot_user":"U00000001","leads":["U00000002","U00000003"],"project":"example-only","instagram_id":"12345","instagram_username":"example.team","bucket":"example-dm-state","mode":"check"}`
	cfg := map[string]string{"INSTAGRAM_DM_CONFIG_JSON": raw, "GOOGLE_CLOUD_PROJECT": "example-only", "GAE_SERVICE": "instagram-dm", "SLACK_BOT_USER_OAUTH_TOKEN": "example", "OPENAI_API_KEY": "example"}
	env := func(k string) string { return cfg[k] }
	if c, e := parseConfig(env); e != nil || c.Mode != "check" || c.ChannelName != "private-testing" {
		t.Fatalf("valid configuration rejected %v", e)
	}
	for _, k := range []string{"OPENAI_API_KEY", "SLACK_BOT_USER_OAUTH_TOKEN", "GAE_SERVICE", "GOOGLE_CLOUD_PROJECT", "INSTAGRAM_DM_CONFIG_JSON"} {
		old := cfg[k]
		cfg[k] = ""
		if _, err := NewHandler(t.Context(), env); err == nil {
			t.Fatal("missing required setting", k)
		}
		cfg[k] = old
	}
	for _, bad := range []string{raw + "{}", strings.Replace(raw, "check", "demo", 1), strings.Replace(raw, "U00000002", "U00000003", 1), strings.Replace(raw, "U00000003", "U00000001", 1), strings.Replace(raw, "private-testing", "", 1), strings.Replace(raw, "12345", "../override", 1), strings.Replace(raw, "example-dm-state", "other/x", 1), strings.Replace(raw, "example.team", "@different", 1), strings.Replace(raw, "{", `{"token":"bad",`, 1)} {
		cfg["INSTAGRAM_DM_CONFIG_JSON"] = bad
		if _, e := parseConfig(env); e == nil {
			t.Fatal("bad configuration accepted")
		}
	}
}

type noToken struct {
	syncMemory
	calls int
}

func (n *noToken) Token(context.Context) (string, error) { n.calls++; return "", errDMToken }
func TestOnlyCronCanRequestSync(t *testing.T) {
	const path = "/tasks/instagram-dm/sync"
	store := &noToken{}
	h := worker{cloud: store}
	for _, tt := range []struct {
		verb, path, headers string
		want                int
	}{
		{"GET", path, "", 403}, {"GET", path, "false", 403}, {"GET", path, "true,true", 403},
		{"POST", path, "true", 403}, {"GET", path + "?since=0", "true", 403}, {"GET", path + "?", "true", 403},
		{"GET", "/tasks/instagram-dm/%73ync", "true", 403}, {"GET", path, "true", 503},
	} {
		r := httptest.NewRequest(tt.verb, tt.path, nil)
		for _, v := range strings.Split(tt.headers, ",") {
			r.Header.Add("X-AppEngine-Cron", v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.want || w.Body.Len() != 0 {
			t.Fatal("status", w.Code)
		}
	}
	if store.calls != 1 {
		t.Fatal("untrusted request reached secret manager")
	}
}

type waitingVault struct {
	syncMemory
	issue error
}

func (s *waitingVault) Token(context.Context) (string, error) { return "", s.issue }
func TestStandbyIsOnlyForTheFirstActivation(t *testing.T) {
	for _, tt := range []struct {
		mode            string
		issue, slackErr error
		gen             int64
		status          int
	}{
		{"live", errUnprovisioned, nil, 0, 204},
		{"live", errUnprovisioned, nil, 1, 503},
		{"live", errUnprovisioned, errVerify, 0, 503},
		{"live", errDMToken, nil, 0, 503},
		{"check", errUnprovisioned, nil, 0, 503},
	} {
		st := &waitingVault{issue: tt.issue}
		st.generation = tt.gen
		slack := &syncFixture{verifyErr: tt.slackErr}
		h := worker{cloud: st, cfg: config{Mode: tt.mode}, slack: slack}
		r := httptest.NewRequest("GET", "/tasks/instagram-dm/sync", nil)
		r.Header.Set("X-AppEngine-Cron", "true")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.status || len(st.writes) > 0 || len(slack.posts) > 0 || w.Body.Len() != 0 {
			t.Fatalf("standby failed %v status=%d", tt, w.Code)
		}
	}
}
