package instagramdm

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

const (
	slackRoot   = "1800000000.000001"
	slackAfter  = "1800000000.000002"
	slackAuth   = `{"ok":true,"team_id":"T00000001","user_id":"U00000001","bot_id":"B00000001"}`
	slackInfo   = `{"ok":true,"channel":{"id":"C00000001","name":"private-testing","is_member":true,"is_private":true,"is_archived":false,"is_shared":false,"is_org_shared":false,"is_ext_shared":false,"is_pending_ext_shared":false}}`
	slackSent   = `{"ok":true,"channel":"C00000001","ts":"1800000000.000001","message":{"user":"U00000001","ts":"1800000000.000001"}}`
	slackFollow = `{"ok":true,"channel":"C00000001","ts":"1800000000.000002","message":{"user":"U00000001","ts":"1800000000.000002","thread_ts":"1800000000.000001"}}`
)

type mockSlackTransport func(*http.Request) (*http.Response, error)

func (f mockSlackTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockSlack(t *testing.T, f mockSlackTransport) Slack {
	t.Helper()
	return Slack{Token: "fake-secret", Team: "T00000001", Bot: "U00000001", Channel: "C00000001", ChannelName: "private-testing", Owners: [2]string{"U00000002", "W00000003"}, HTTP: &http.Client{Transport: mockSlackTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "slack.com" || r.Header.Get("Authorization") != "Bearer fake-secret" || strings.Contains(r.URL.RawQuery, "fake-secret") {
			t.Fatal("bad Slack transport")
		}
		return f(r)
	})}}
}
func slackResponse(body string) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestSlackVerifyRecipient(t *testing.T) {
	negative := [][2]string{
		{strings.Replace(slackAuth, "T00000001", "T00000002", 1), slackInfo},
		{strings.Replace(slackAuth, "U00000001", "U00000002", 1), slackInfo},
		{strings.Replace(slackAuth, "B00000001", "", 1), slackInfo},
		{slackAuth, strings.Replace(slackInfo, "C00000001", "C00000002", 1)},
		{slackAuth, strings.Replace(slackInfo, "private-testing", "other", 1)},
		{slackAuth, strings.Replace(slackInfo, `"is_private":true`, `"is_private":false`, 1)},
		{slackAuth, strings.Replace(slackInfo, `"is_member":true`, `"is_member":false`, 1)},
		{slackAuth, strings.Replace(slackInfo, `"is_ext_shared":false,`, "", 1)},
		{slackAuth, `{"ok":false,"error":"private_info"}`},
	}
	for _, key := range []string{"is_archived", "is_shared", "is_ext_shared", "is_pending_ext_shared", "is_org_shared", "is_mpim", "is_im"} {
		info := strings.Replace(slackInfo, `"`+key+`":false`, `"`+key+`":true`, 1)
		if info == slackInfo {
			info = strings.Replace(slackInfo, `"is_member":true`, `"is_member":true,"`+key+`":true`, 1)
		}
		negative = append(negative, [2]string{slackAuth, info})
	}
	for i, pair := range append(negative, [2]string{slackAuth, slackInfo}) {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			phase := 0
			s := mockSlack(t, func(r *http.Request) (*http.Response, error) {
				phase++
				switch {
				case phase == 1 && r.URL.Path == "/api/auth.test" && r.Method == "POST" && r.URL.RawQuery == "":
					return slackResponse(pair[0])
				case phase == 2 && r.URL.Path == "/api/conversations.info" && r.Method == "GET" && r.URL.Query().Get("channel") == "C00000001":
					return slackResponse(pair[1])
				default:
					t.Fatal("bad verification sequence")
					return nil, nil
				}
			})
			err := s.Verify(t.Context())
			if (i < len(negative)) != (err != nil) || err != nil && strings.Contains(err.Error(), "private_info") || err == nil && phase != 2 {
				t.Fatal(err)
			}
		})
	}
}

func TestSlackNotifyAndRemind(t *testing.T) {
	dm := strings.Repeat("日", 2998) + "<&>😃 <!channel><@U00000001> @here https://example.invalid/\n" + strings.Repeat("😀", 1510)
	count := 0
	s := mockSlack(t, func(r *http.Request) (*http.Response, error) {
		count++
		if r.URL.Path != "/api/chat.postMessage" || r.Method != "POST" || r.URL.RawQuery != "" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			t.Fatal("unexpected endpoint")
		}
		var raw struct {
			Channel   string `json:"channel"`
			Thread    string `json:"thread_ts"`
			Summary   string `json:"text"`
			Parse     string `json:"parse"`
			Links     *bool  `json:"unfurl_links"`
			Media     *bool  `json:"unfurl_media"`
			Names     *bool  `json:"link_names"`
			Broadcast *bool  `json:"reply_broadcast"`
			Blocks    []struct {
				Type string
				Text struct {
					Type string
					Text string
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		for _, v := range []*bool{raw.Links, raw.Media, raw.Names, raw.Broadcast} {
			if v == nil || *v {
				t.Fatal("unsafe message options")
			}
		}
		if raw.Channel != "C00000001" || raw.Parse != "none" || len(raw.Blocks) == 0 || raw.Blocks[0].Text.Type != "mrkdwn" || strings.Contains(raw.Summary, "example.invalid") {
			t.Fatal("unsafe header")
		}
		var got strings.Builder
		var formatting strings.Builder
		for _, b := range raw.Blocks {
			if b.Type != "section" || len(utf16.Encode([]rune(b.Text.Text))) > 3000 {
				t.Fatal("invalid Slack block")
			}
			switch b.Text.Type {
			case "plain_text":
				if strings.ContainsAny(b.Text.Text, "<>") {
					t.Fatal("injected mention")
				}
				got.WriteString(html.UnescapeString(b.Text.Text))
			case "mrkdwn":
				formatting.WriteString(b.Text.Text)
			default:
				t.Fatal("unexpected block type")
			}
		}
		for _, v := range []string{formatting.String(), raw.Summary} {
			if strings.Contains(v, "<@U00000001>") || strings.Contains(v, "@here") || strings.Contains(v, "<!channel>") {
				t.Fatal("untrusted content")
			}
			if count == 1 {
				if !strings.Contains(v, "<@U00000002> <@W00000003>") || strings.Count(v, "<@") != 2 || !strings.Contains(v, "@sample") || !strings.Contains(v, "01/02 08:15 JST") {
					t.Fatal("missing owners, sender or JST timestamp")
				}
			} else if strings.Contains(v, "<@") {
				t.Fatal("duplicate mention")
			}
		}
		switch count {
		case 1:
			if got.String() != dm || raw.Thread != "" || !strings.Contains(formatting.String(), "リマインド停止") {
				t.Fatal("parent did not preserve body")
			}
			return slackResponse(slackSent)
		case 2:
			if got.String() != "続報" || !strings.Contains(raw.Summary, "受信") {
				t.Fatal("inbound reply")
			}
		case 3:
			if got.String() != "公式からの手動返信" || !strings.Contains(raw.Summary, "返信") {
				t.Fatal("outbound reply")
			}
		case 4:
			if !strings.Contains(got.String(), "Instagramで内容を確認") {
				t.Fatal("missing attachment hint")
			}
		case 5:
			if !strings.Contains(raw.Summary, "24時間") || !strings.Contains(formatting.String(), inboxLink) {
				t.Fatal("reminder")
			}
		default:
			t.Fatal("unexpected request")
		}
		if raw.Thread != slackRoot {
			t.Fatal("missing thread")
		}
		return slackResponse(slackFollow)
	})
	at := time.Date(2027, 1, 1, 23, 15, 0, 0, time.UTC)
	root, err := s.Notify(t.Context(), "", "sample", dm, at, false)
	if err != nil || root != slackRoot {
		t.Fatal(err)
	}
	for _, body := range []string{"続報", "公式からの手動返信", ""} {
		ts, err := s.Notify(t.Context(), root, "<!channel>", body, at, body == "公式からの手動返信")
		if err != nil || ts != slackAfter {
			t.Fatal(err)
		}
	}
	if ts, err := s.Remind(t.Context(), root); err != nil || ts != slackAfter || count != 5 {
		t.Fatal(err)
	}
}

func TestSlackRejectBeforeRequest(t *testing.T) {
	s := mockSlack(t, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected request"); return nil, nil })
	ctx := t.Context()
	for _, k := range []string{"", "a", "1800000000.000001\n", "1.2"} {
		if _, e := s.Remind(ctx, k); e == nil {
			t.Fatal("invalid reminder")
		}
		if _, e := s.Stopped(ctx, k, slackRoot); e == nil {
			t.Fatal("invalid thread")
		}
		if _, e := s.Notify(ctx, k, "", "test", time.Now(), true); e == nil {
			t.Fatal("invalid reply")
		}
	}
	if _, e := s.Stopped(ctx, slackAfter, slackRoot); e == nil {
		t.Fatal("inverted range")
	}
	s.Owners[1] = s.Owners[0]
	if err := s.Verify(ctx); err == nil {
		t.Fatal("duplicate owners")
	}
}

func TestSlackDeliveryErrors(t *testing.T) {
	for _, tc := range []struct {
		code      int
		response  string
		uncertain bool
	}{
		{200, `{"ok":false,"error":"missing_scope"}`, false},
		{200, `{"ok":false,"error":"internal_error"}`, true},
		{200, `{"ok":false,"error":"sensitive"}`, true},
		{200, `{"ok":true}`, true},
		{200, `bad sensitive payload`, true},
		{200, strings.Replace(slackSent, "C00000001", "C00000002", 1), true},
		{200, strings.Replace(slackSent, "U00000001", "U00000002", 1), true},
		{200, slackFollow, true},
		{200, strings.Repeat("!", 2<<20+1), true},
		{429, "", false}, {503, "", true}, {307, "", true}, {0, "", true},
	} {
		count := 0
		s := mockSlack(t, func(r *http.Request) (*http.Response, error) {
			count++
			if tc.code == 0 {
				return nil, errors.New("sensitive")
			}
			res, _ := slackResponse(tc.response)
			res.StatusCode = tc.code
			if tc.code == 307 {
				res.Header.Set("Location", "https://example.invalid/")
			}
			return res, nil
		})
		ts, err := s.Notify(t.Context(), "", "sample", "sensitive", time.Now(), false)
		if ts != "" || err == nil || errors.Is(err, ErrUncertain) != tc.uncertain || count != 1 || strings.Contains(err.Error(), "sensitive") {
			t.Fatalf("code=%d count=%d err=%v", tc.code, count, err)
		}
	}
}

func TestSlackStopPhrases(t *testing.T) {
	const bot = "U00000001"
	for _, s := range []string{"返信不要です！", "リマインド停止", "この件はもう大丈夫。", "次のDMが来るまでリマインド一旦停止", "一旦通知止めてください", "止めて！", "返信は不要", "リマインドを止めて", "次のメッセージまで停止", "もう返信不要"} {
		if !IsStopCommand("<@"+bot+"> "+s, bot) {
			t.Error(s)
		}
	}
	for _, s := range []string{"<@U00000001>リマインド停止しないで", "返信不要", "<@U00000001>ありがとう", "<@U00000002>返信不要", "引用 <@U00000001>返信不要", "<@U00000001>返信不要？", "<@U00000001>リマインド停止でいい？", "<@U00000001>返信不要\n追加", "<@U00000001>停止してください、でも今じゃない"} {
		if IsStopCommand(s, bot) {
			t.Error(s)
		}
	}
}

func TestSlackThreadStop(t *testing.T) {
	const valid = `{"type":"message","text":"<@U00000001> 返信不要","thread_ts":"1800000000.000001","ts":"1800000000.000003","user":"W00000003"}`
	ignore := []string{strings.Replace(valid, "W00000003", "U00000004", 1), strings.Replace(valid, "1800000000.000003", slackAfter, 1), strings.Replace(valid, slackRoot, slackAfter, 1), strings.Replace(valid, "返信不要", "返信不要？", 1)}
	for _, field := range []string{`"channel":"C00000002"`, `"edited":{}`, `"bot_id":"B123"`, `"hidden":true`, `"subtype":"message_changed"`} {
		ignore = append(ignore, `{`+field+","+valid[1:])
	}
	first := `{"ok":true,"has_more":true,"messages":[` + strings.Join(ignore, ",") + `],"response_metadata":{"next_cursor":"next/+="}}`
	for _, tc := range []struct {
		response        string
		stopped, failed bool
	}{
		{`{"ok":true,"messages":[` + valid + `]}`, true, false},
		{`{"ok":true,"messages":[]}`, false, false},
		{`{"ok":true,"messages":[` + strings.Replace(valid, "W00000003", "U00000002", 1) + `]}`, true, false},
		{first, false, true},
		{`{"ok":false,"error":"missing_scope"}`, false, true},
		{`{"ok":true,"messages":[],"has_more":true}`, false, true},
		{`{"ok":true}`, false, true},
		{`{"ok":true,"messages":[` + strings.Replace(valid, "1800000000.000003", "bad", 1) + `]}`, false, true},
	} {
		calls := 0
		s := mockSlack(t, func(r *http.Request) (*http.Response, error) {
			calls++
			q := r.URL.Query()
			if r.Method != "GET" || r.URL.Path != "/api/conversations.replies" || q.Get("channel") != "C00000001" || q.Get("ts") != slackRoot || q.Get("oldest") != slackAfter || q.Get("limit") != "15" || q.Get("inclusive") != "false" {
				t.Fatal("wrong reply parameters")
			}
			if calls == 1 && q.Get("cursor") == "" {
				return slackResponse(first)
			}
			if calls != 2 || q.Get("cursor") != "next/+=" {
				t.Fatal("wrong cursor")
			}
			return slackResponse(tc.response)
		})
		got, e := s.Stopped(t.Context(), slackRoot, slackAfter)
		if got != tc.stopped || (e != nil) != tc.failed || calls != 2 {
			t.Fatal(got, e, calls)
		}
	}
}
