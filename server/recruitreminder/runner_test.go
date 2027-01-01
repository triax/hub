package recruitreminder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/sheets/v4"
)

func TestWorkerConfiguration(t *testing.T) {
	const raw = `{"project":"example-only","spreadsheet":"example_spreadsheet_01","team":"T00000001","channel":"C00000001","channel_name":"test-room","bot_user":"U00000001","leads":["U00000002","W00000003"]}`
	env := map[string]string{
		"RECRUIT_REMINDER_CONFIG_JSON": raw, "SLACK_BOT_USER_OAUTH_TOKEN": "dummy",
		"GOOGLE_CLOUD_PROJECT": "example-only", "GAE_SERVICE": "default", "HUB_RECRUIT_MODE": "check",
	}
	get := func(k string) string { return env[k] }
	if c, err := parseConfig(get); err != nil || c.BotUser != "U00000001" || len(c.Leads) != 2 {
		t.Fatal("valid configuration rejected")
	}
	for _, replace := range [][2]string{
		{"example-only", "another-project"}, {"C00000001", "D00000001"}, {"W00000003", "U00000002"}, {"W00000003", "U00000001"},
		{"example_spreadsheet_01", "not/a/url"}, {"test-room", "@here"}, {"T00000001", "bad"}, {"U00000002", ""},
		{`,"W00000003"`, ""}, {`"leads"`, `"extra":true,"leads"`}, {"}", "} {}"},
	} {
		env["RECRUIT_REMINDER_CONFIG_JSON"] = strings.Replace(raw, replace[0], replace[1], 1)
		if _, err := NewHandler(context.Background(), get); err != errConfig {
			t.Error("bad routing configuration accepted")
		}
	}
	env["RECRUIT_REMINDER_CONFIG_JSON"] = raw
	for key, value := range map[string]string{"GAE_SERVICE": "other", "SLACK_BOT_USER_OAUTH_TOKEN": "", "GOOGLE_CLOUD_PROJECT": "test-other"} {
		saved := env[key]
		env[key] = value
		if _, err := parseConfig(get); err == nil {
			t.Errorf("bad %s accepted", key)
		}
		env[key] = saved
	}
}

func jobPath(k Kind) string {
	if k == Summary {
		return "summary"
	}
	return "remind/" + string(k)
}

func jobStatus(w *worker, k Kind) int {
	req := httptest.NewRequest("GET", "/tasks/recruit/"+jobPath(k), nil)
	req.Header.Set("X-Appengine-Cron", "true")
	out := httptest.NewRecorder()
	w.ServeHTTP(out, req)
	return out.Code
}

func TestWorkerRejectsUntrustedRequests(t *testing.T) {
	w := &worker{now: func() time.Time { return time.Date(2027, 1, 4, 18, 0, 0, 0, JST) }}
	for _, tc := range []struct {
		method, path, header string
		status               int
	}{
		{"GET", "/tasks/recruit/remind/eve", "", 403},
		{"GET", "/tasks/recruit/remind/eve", "false", 403},
		{"POST", "/tasks/recruit/remind/eve", "true", 403},
		{"GET", "/tasks/recruit/remind/eve?channel=other", "true", 403},
		{"GET", "/tasks/recruit/eve", "true", 404},
		{"GET", "/tasks/recruit/remind/summary", "true", 404},
		{"GET", "/tasks/recruit/other", "true", 404},
		{"GET", "/tasks/recruit/remind/%65ve", "true", 404},
		{"GET", "/other/eve", "true", 404},
		{"GET", "/tasks/recruit/remind/meal", "true", 204},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("X-Appengine-Cron", tc.header)
		out := httptest.NewRecorder()
		w.ServeHTTP(out, r)
		if out.Code != tc.status || out.Body.Len() != 0 {
			t.Errorf("unexpected status %d for %#v", out.Code, tc)
		}
	}
}

type recordedPost struct {
	Text   string
	Parent string `json:"thread_ts"`
}

type runFixture struct {
	doc        *sheets.Spreadsheet
	reserved   map[int64]*sheets.DeveloperMetadata
	posts      []recordedPost
	reads      int
	failPost   int
	badChannel bool
}

// Exercise cron -> Google Sheets -> pinned Slack -> parent and replies.
// Every HTTP request uses a memory transport. An unexpected endpoint fails.
func mockWorker(t *testing.T, now time.Time) (*worker, *runFixture) {
	t.Helper()
	f := &runFixture{doc: ledgerFixture(), reserved: map[int64]*sheets.DeveloperMetadata{}}
	f.doc.SpreadsheetId = "book"
	m := f.doc.Sheets[1].Data[0]
	m.RowData[1] = ledgerRow("担当甲", "U00000003")
	m.RowData = append(m.RowData, ledgerRow("担当丙", "U00000004"), ledgerRow("担当丁", "U00000005"))
	w := &worker{book: "book", leads: [2]string{"U00000003", "W00000002"}, now: func() time.Time { return now.UTC() }}
	w.svc = claimService(t, func(r *http.Request) (int, any) {
		switch r.URL.Path {
		case "/v4/spreadsheets/book":
			return 200, f.doc
		case "/v4/spreadsheets/book/developerMetadata:search":
			return 200, &sheets.SearchDeveloperMetadataResponse{}
		case "/v4/spreadsheets/book:batchUpdate":
			var b sheets.BatchUpdateSpreadsheetRequest
			if json.NewDecoder(r.Body).Decode(&b) != nil || len(b.Requests) != 1 || b.Requests[0].CreateDeveloperMetadata == nil {
				t.Fatal("unexpected sheet modification")
			}
			marker := b.Requests[0].CreateDeveloperMetadata.DeveloperMetadata
			if f.reserved[marker.MetadataId] != nil {
				return 400, "taken"
			}
			f.reserved[marker.MetadataId] = marker
			return 200, claimCreated(marker, 1)
		}
		if strings.HasPrefix(r.URL.Path, "/v4/spreadsheets/book/developerMetadata/") {
			for id, m := range f.reserved {
				if strings.HasSuffix(r.URL.Path, "/"+strconv.FormatInt(id, 10)) {
					return 200, m
				}
			}
		}
		t.Fatalf("unexpected Google endpoint %s", r.URL.Path)
		return 500, nil
	})
	w.slack = slackAdapter(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/auth.test":
			f.reads++
			return mockSlackResponse(mockAuth)
		case "/api/conversations.info":
			if f.badChannel {
				return mockSlackResponse(`{"ok":false}`)
			}
			return mockSlackResponse(mockInfo)
		case "/api/conversations.members":
			return mockSlackResponse(`{"ok":true,"members":["U00000001","W00000002","U00000003","U00000004"]}`)
		case "/api/chat.postMessage":
			var msg recordedPost
			if json.NewDecoder(r.Body).Decode(&msg) != nil || len(f.reserved) == 0 {
				t.Fatal("missing reservation")
			}
			f.posts = append(f.posts, msg)
			if len(f.posts) == f.failPost {
				return mockSlackResponse(`{"ok":false}`)
			}
			if msg.Parent != "" {
				return mockSlackResponse(mockReply)
			}
			return mockSlackResponse(mockSent)
		}
		t.Fatalf("unexpected Slack endpoint %s", r.URL.Path)
		return nil, nil
	})
	return w, f
}

func TestSummaryDeliveryAndDuplicateRun(t *testing.T) {
	w, f := mockWorker(t, time.Date(2027, 1, 4, 18, 0, 0, 0, JST))
	d := f.doc.Sheets[2].Data[0]
	d.RowData = append(d.RowData,
		ledgerRow("1", "予定超過", "", "", "", "", "連絡中（LINE）", "担当甲, 担当丙, 担当丁", "食事をする", "2027/01/03"),
		ledgerRow("2", "参加後", "", "", "", "", "練習参加済", "担当 乙", "次アクション未定"),
		ledgerRow("3", "日付なし", "", "", "", "", "連絡中（メール）", "担当丙", "食事をする"),
		ledgerRow("4", "次回未定", "", "", "", "", "連絡中（インスタ）", "担当甲", ""),
	)
	for range 2 {
		if jobStatus(w, Summary) != 204 {
			t.Fatal("summary failed")
		}
	}
	if len(f.posts) != 5 || len(f.reserved) != 1 {
		t.Fatal("expected one parent and four replies")
	}
	for i, msg := range f.posts {
		if !strings.Contains(msg.Text, "/d/book/edit#gid=5|") || strings.Contains(msg.Text, "<@U00000005>") {
			t.Error("wrong sheet or nonmember tagged")
		}
		for _, lead := range w.leads {
			if strings.Contains(msg.Text, "<@"+lead+">") != (i == 0) {
				t.Error("coordinator may only be tagged on the parent")
			}
		}
		if (i == 0 && msg.Parent != "") || (i != 0 && msg.Parent != mockTS) {
			t.Error("wrong thread")
		}
		if strings.Contains(msg.Text, "<@U00000004>") != (i == 1 || i == 3) {
			t.Error("owner tagged on unrelated page")
		}
	}
	if !strings.Contains(f.posts[1].Text, "通知先を要確認") {
		t.Error("missing unresolved owner label")
	}
}

func TestDeliveryStopsAtFailureAndEmptySnapshotIsFinal(t *testing.T) {
	now := time.Date(2027, 1, 4, 18, 0, 0, 0, JST)
	w, f := mockWorker(t, now)
	d := f.doc.Sheets[2].Data[0]
	d.RowData = append(d.RowData, ledgerRow("x", "候補", "", "", "", "", "連絡中（メール）", "担当丙"))
	f.failPost = 2
	if jobStatus(w, Summary) != 500 || jobStatus(w, Summary) != 204 || len(f.posts) != 2 {
		t.Fatal("failed thread was replayed")
	}
	w, f = mockWorker(t, now)
	if jobStatus(w, Eve) != 204 || f.reads != 0 || len(f.reserved) != 1 {
		t.Fatal("empty run must only reserve")
	}
	d = f.doc.Sheets[2].Data[0]
	d.RowData = append(d.RowData, ledgerRow("y", "候補", "", "", "", "", "連絡中（メール）", "担当丙", "練習参加する", "2027/1/5"))
	if jobStatus(w, Eve) != 204 || len(f.posts) != 0 {
		t.Fatal("late row triggered catch-up")
	}
	if jobStatus(w, Summary) != 204 || len(f.posts) != 1 || len(f.reserved) != 2 {
		t.Fatal("different Monday job suppressed")
	}
}

func TestDeliveryRequiresVerifiedDestination(t *testing.T) {
	w, f := mockWorker(t, time.Date(2027, 1, 4, 9, 0, 0, 0, JST))
	f.badChannel = true
	if jobStatus(w, Week) != 500 || len(f.reserved) != 0 {
		t.Fatal("invalid channel")
	}
	f.badChannel = false
	w.leads[0] = "U00000005"
	if jobStatus(w, Week) != 500 || len(f.reserved) != 0 || len(f.posts) != 0 {
		t.Fatal("absent lead")
	}
	w.leads[0] = "U00000003"
	if jobStatus(w, Week) != 204 || len(f.posts) != 1 || f.posts[0].Parent != "" {
		t.Fatal("valid weekly delivery failed")
	}
}

func TestOffScheduleWeekCheckReadsOnly(t *testing.T) {
	w, f := mockWorker(t, time.Date(2027, 1, 4, 9, 15, 0, 0, JST))
	w.key = "unused"
	// The mock ledger has people who would be notified in the normal window.
	if jobStatus(w, Week) != 204 || f.reads != 1 {
		t.Fatal("missing connection check")
	}
	f.doc.Sheets[2].Data[0].RowData = f.doc.Sheets[2].Data[0].RowData[:1]
	if jobStatus(w, Week) != 204 || f.reads != 2 {
		t.Fatal("empty ledger skipped destination check")
	}
	f.badChannel = true
	if jobStatus(w, Week) != 500 || f.reads != 3 {
		t.Fatal("failed destination check should surface")
	}
	f.doc.Sheets[2].Data[0].RowData = nil
	if jobStatus(w, Week) != 500 || f.reads != 3 {
		t.Fatal("invalid ledger should stop before Slack")
	}
	if len(f.reserved) != 0 || len(f.posts) != 0 {
		t.Fatal("check wrote to production")
	}
}

func TestCheckModeNeverReservesEvenWhenDue(t *testing.T) {
	for k, hour := range map[Kind]int{Week: 9, Meal: 12, Eve: 18, Follow: 19, Summary: 18} {
		w, f := mockWorker(t, time.Date(2027, 1, 4, hour, 0, 0, 0, JST))
		check := newCheck(w.svc, w.book, w.leads, w.slack)
		for _, tt := range []struct {
			prefix string
			h      http.Handler
			want   int
		}{
			{"/tasks/check/recruit/", w, 404},
			{"/tasks/recruit/", check, 404},
			{"/tasks/check/recruit/", check, 204},
		} {
			r := httptest.NewRequest("GET", tt.prefix+jobPath(k), nil)
			r.Header.Set("X-AppEngine-Cron", "true")
			out := httptest.NewRecorder()
			tt.h.ServeHTTP(out, r)
			if out.Code != tt.want {
				t.Fatalf("%s %s: %d", tt.prefix, k, out.Code)
			}
		}
		if len(f.posts) != 0 || len(f.reserved) != 0 || f.reads != 1 {
			t.Fatalf("確認モードで副作用 %s", k)
		}
	}
}

// 別の実行主体と新しいワーカーでも、同じ台帳の予約を使う。
func TestMigrationKeepsReservations(t *testing.T) {
	for k, hour := range map[Kind]int{Week: 9, Meal: 12, Eve: 18, Follow: 19, Summary: 18} {
		t.Run(string(k), func(t *testing.T) {
			now := time.Date(2027, 1, 4, hour, 0, 0, 0, JST)
			before, old := mockWorker(t, now)
			if jobStatus(before, k) != 204 || len(old.reserved) != 1 {
				t.Fatal("移行前の予約に失敗")
			}
			after, fresh := mockWorker(t, now)
			fresh.reserved = old.reserved
			if jobStatus(after, k) != 204 || len(fresh.reserved) != 1 || len(fresh.posts) != 0 {
				t.Fatal("移行後に予約が重複")
			}
		})
	}
}
