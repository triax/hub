package instagramdm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type igMockRT func(*http.Request) (*http.Response, error)

func (f igMockRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockIG(t *testing.T, read func(*http.Request) string) Instagram {
	t.Helper()
	return Instagram{AccountID: "456", Username: "Team", Token: "sensitive-token", HTTP: &http.Client{Transport: igMockRT(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.Body != nil || r.URL.Scheme != "https" || r.URL.Host != "graph.facebook.com" || !strings.HasPrefix(r.URL.Path, "/v27.0/") ||
			r.Header.Get("Authorization") != "Bearer sensitive-token" || len(r.Header) != 1 || strings.Contains(r.URL.String(), "sensitive-token") {
			t.Fatal("not a restricted GET")
		}
		if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 10*time.Second {
			t.Fatal("missing timeout")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(read(r)))}, nil
	})}}
}

const sampleAccount = `{"id":"456","username":"team"}`
const samplePeople = `{"data":[{"id":"789","username":"peer"},{"id":"456","username":"team"}]}`

func TestIGVerify(t *testing.T) {
	for _, data := range []string{
		`{"data":[` + sampleAccount + `]}`,
		`{"data":[]}`, `{"data":[` + sampleAccount + `,` + sampleAccount + `]}`, `{"data":[` + sampleAccount + `],"paging":{"next":"https://example.invalid"}}`,
		`{"data":[{"id":"567","username":"team"}]}`, `{"data":[{"id":"456","username":"other"}]}`,
		`{"error":{"message":"private"},"data":[` + sampleAccount + `]}`, `not json`,
	} {
		g := mockIG(t, func(r *http.Request) string {
			if r.URL.RequestURI() != "/v27.0/me/assigned_instagram_accounts?fields=id%2Cusername&limit=2" {
				t.Fatal("unexpected identity endpoint")
			}
			return data
		})
		if err := g.Verify(context.Background()); (err == nil) != (data == `{"data":[`+sampleAccount+`]}`) {
			t.Fatal("incorrect account check")
		}
	}
}

func TestIGRecent(t *testing.T) {
	const since = 1735689600
	row := func(id, ts, people string) string {
		return fmt.Sprintf(`{"id":%q,"participants":%s,"updated_time":%s}`, id, people, ts)
	}
	first := row("a-b==", `"2025-01-01T00:00:02+0000"`, samplePeople)
	second := row("c", `"2025-01-01T00:00:01Z"`, `{"data":[{"id":"999","username":"TEAM"},{"id":"888","username":"new_name"}]}`)
	group := row("group", `"1735689601"`, `{"data":[{"id":"456"},{"id":"444"},{"id":"555"}]}`)
	last := row("d", `"1735689600"`, samplePeople)
	old := row("e", "1735689599", samplePeople)
	calls := 0
	g := mockIG(t, func(r *http.Request) string {
		calls++
		q := r.URL.Query()
		if r.URL.Path != "/v27.0/456/conversations" || q.Get("fields") != "id,participants,updated_time" || q.Get("platform") != "instagram" || q.Get("limit") != "25" {
			t.Fatal("conversation fields")
		}
		switch calls {
		case 1:
			if len(q) != 3 {
				t.Fatal("unexpected initial paging")
			}
			return `{"data":[` + first + "," + second + "," + group + `],"paging":{"next":"https://untrusted.invalid/?method=POST","cursors":{"after":"tok+="}}}`
		case 2:
			if len(q) != 4 || q.Get("after") != "tok+=" {
				t.Fatal("unsafe cursor")
			}
			return `{"data":[` + second + "," + last + "," + old + `],"paging":{"next":"ignore","cursors":{"after":"unused"}}}`
		default:
			t.Fatal("read past boundary")
		}
		return ""
	})
	got, err := g.Recent(context.Background(), since)
	if err != nil || calls != 2 || len(got) != 3 || got[0].ID != "a-b==" || got[1].OwnID != "999" || got[1].PeerID != "888" || got[2].Updated != since || got[2].Username != "peer" {
		t.Fatalf("bad page: %v", err)
	}
}

func TestIGRecentBounded(t *testing.T) {
	for _, data := range []string{
		`{"data":[{"id":"foo","participants":` + samplePeople + `,"updated_time":"not-time"}]}`,
		`{"data":[{"id":"foo","updated_time":99}]}`,
		`{"data":[{"id":"foo","participants":{"data":[{"id":"A"},{"id":"B"}]},"updated_time":99}]}`,
		`{"data":[],"paging":{"next":"ignore"}}`,
		`{"data":[],"paging":{"next":"ignore","cursors":{"after":"bad&method=POST"}}}`,
		`{"data":[],"paging":{"next":"ignore","cursors":{"after":"same"}}}`,
		`{}`,
	} {
		calls := 0
		g := mockIG(t, func(*http.Request) string { calls++; return data })
		if _, err := g.Recent(context.Background(), 1); err == nil || calls > 2 {
			t.Fatal("invalid or looping page")
		}
	}
	calls := 0
	g := mockIG(t, func(*http.Request) string {
		calls++
		return fmt.Sprintf(`{"data":[],"paging":{"next":"ignore","cursors":{"after":"cursor%d"}}}`, calls)
	})
	if _, err := g.Recent(context.Background(), 1); err == nil || calls != 10 {
		t.Fatal("missing page cap")
	}
}

func igSampleDetail(i int) string {
	from, to, text := "789", "456", "参加したいです"
	if i%2 == 0 {
		from, to, text = "456", "789", ""
	}
	return fmt.Sprintf(`{"id":"mid.$a:+%d=","created_time":"%d","from":{"id":%q},"to":{"data":[{"id":%q}]},"message":%q}`, i, i, from, to, text)
}

func TestIGMessages(t *testing.T) {
	c := Conversation{ID: "abc==", PeerID: "789", OwnID: "456"}
	for _, tc := range []struct {
		since, start, first, count int
		full                       bool
	}{
		{100, 90, 96, 5, false}, {99, 97, 97, 4, false}, {94, 99, 99, 2, false},
		{101, 98, 0, 0, false}, {81, 1, 81, 20, true}, {82, 1, 81, 20, false},
	} {
		calls := 0
		g := mockIG(t, func(r *http.Request) string {
			calls++
			if calls == 1 {
				if r.URL.Path != "/v27.0/abc==" || r.URL.Query().Get("fields") != "messages.limit(20){id,created_time}" || len(r.URL.Query()) != 1 {
					t.Fatal("unexpected header request")
				}
				var rows []map[string]any
				for i := 100; i > 80; i-- {
					rows = append(rows, map[string]any{"id": fmt.Sprintf("mid.$a:+%d=", i), "created_time": i})
				}
				encoded, _ := json.Marshal(rows)
				return `{"messages":{"data":` + string(encoded) + `}}`
			}
			i := tc.first + calls - 2
			if i < tc.start || i > 100 || r.URL.Path != fmt.Sprintf("/v27.0/mid.$a:+%d=", i) || r.URL.Query().Get("fields") != "id,created_time,from,to,message" || len(r.URL.Query()) != 1 {
				t.Fatal("unexpected message read")
			}
			return igSampleDetail(i)
		})
		got, err := g.Messages(context.Background(), c, int64(tc.since), int64(tc.start))
		if err != nil && err != ErrWindowFull || (err == ErrWindowFull) != tc.full || calls != 1+tc.count || len(got) != tc.count {
			t.Fatalf("window failed %+v: calls=%d err=%v", tc, calls, err)
		}
		for i, m := range got {
			if m.At != int64(tc.first+i) || m.Outgoing != (m.At%2 == 0) || m.Text == "" || (!m.Outgoing && m.Text != "参加したいです") {
				t.Fatal("wrong message order/direction or missing fallback")
			}
		}
	}
}

func TestIGRejectUnexpectedMessage(t *testing.T) {
	c := Conversation{ID: "thread", PeerID: "789", OwnID: "456"}
	const header = `{"messages":{"data":[{"id":"mid.$a:+1=","created_time":"1"}]}}`
	for _, detail := range []string{
		igSampleDetail(3), strings.Replace(igSampleDetail(1), "789", "777", 1),
		strings.Replace(igSampleDetail(1), "456", "777", 1), strings.Replace(igSampleDetail(1), `"456"}`, `"456"},{"id":"extra"}`, 1),
		strings.Replace(igSampleDetail(1), `"created_time":"1"`, `"created_time":"2"`, 1),
	} {
		g := mockIG(t, func(r *http.Request) string {
			if r.URL.Path == "/v27.0/thread" {
				return header
			}
			return detail
		})
		if items, err := g.Messages(context.Background(), c, 1, 1); err == nil || items != nil {
			t.Fatal("unsafe message")
		}
	}
	for _, id := range []string{"../me", "me", "a%252Fmessages", "x?method=POST", "#", "abc/456", "messages/", ""} {
		g := mockIG(t, func(*http.Request) string { t.Fatal("untrusted path reached transport"); return "" })
		c.ID = id
		if _, err := g.Messages(context.Background(), c, 1, 1); err == nil {
			t.Fatal("unsafe path")
		}
	}
}

func TestIGRestrictedTransport(t *testing.T) {
	calls := 0
	g := mockIG(t, func(*http.Request) string { t.Fatal("network attempt"); return "" })
	if err := g.get(context.Background(), igRead(127), "", nil); err == nil {
		t.Fatal("unrecognized operation")
	}
	invalid := g
	invalid.Token = "fake\r\nX-HTTP-Method-Override: POST"
	if invalid.Verify(context.Background()) == nil {
		t.Fatal("invalid auth header")
	}
	invalid = g
	invalid.AccountID = "../me"
	if _, err := invalid.Recent(context.Background(), 1); err == nil {
		t.Fatal("invalid account")
	}
	g.HTTP.Transport = igMockRT(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls != 1 {
			t.Fatal("redirect followed")
		}
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://untrusted.invalid/messages"}}, Body: io.NopCloser(strings.NewReader("sensitive"))}, nil
	})
	if err := g.Verify(context.Background()); err != errIGRead || calls != 1 {
		t.Fatal("redirect allowed or error leaked")
	}
}
