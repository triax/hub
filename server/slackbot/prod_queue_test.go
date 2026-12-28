package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/triax/hub/server/recruit"
)

func TestProdWorkerRequireSheetsOnly(t *testing.T) {
	for _, cfg := range [][2]string{{"", ""}, {"other", ""}, {"sheets-v1", "(default)"}, {"sheets-v1", "recruit-prod"}} {
		get := func(key string) string {
			switch key {
			case "RECRUIT_STATE_BACKEND":
				return cfg[0]
			case "RECRUIT_DATABASE_ID":
				return cfg[1]
			}
			t.Fatalf("invalid backend %q reached %s", cfg, key)
			return ""
		}
		if worker, err := NewProductionWorker(t.Context(), get); worker != nil || !errors.Is(err, recruit.ErrInvalid) {
			t.Errorf("accepted backend %q", cfg)
		}
	}
}

func prodCronRequest() *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/tasks/recruit/daily", nil)
	r.Header.Set("X-AppEngine-Cron", "true")
	return r
}

func queuedDailyRequest(t *testing.T, j prodJob) *http.Request {
	t.Helper()
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	r := prodTaskRequest(string(data))
	r.Header.Set("X-AppEngine-TaskName", j.dailyTaskName())
	return r
}

func TestProdDailyCronUsesCommonQueue(t *testing.T) {
	bot, q := prodIngressFixture()
	until := time.Date(2027, 2, 4, 9, 0, 0, 0, prodJST)
	for _, edit := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("X-AppEngine-Cron") },
		func(r *http.Request) { r.Header.Set("X-AppEngine-Cron", "false") },
		func(r *http.Request) { r.Header.Set("X-AppEngine-QueueName", "trial") },
		func(r *http.Request) { r.Method = http.MethodPost },
		func(r *http.Request) { r.URL.Path = prodWorkerURI },
	} {
		w, req := httptest.NewRecorder(), prodCronRequest()
		edit(req)
		bot.RecruitDaily(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("unauthorized cron status %d", w.Code)
		}
	}
	w := httptest.NewRecorder()
	(&Bot{}).RecruitDaily(w, prodCronRequest())
	if w.Code != http.StatusNotFound || q.count() != 0 {
		t.Fatal("cron enabled before production configuration")
	}
	trigger := func(when time.Time, expected int) {
		t.Helper()
		w := httptest.NewRecorder()
		bot.production.queueDaily(w, prodCronRequest(), when.UTC())
		if w.Code != expected {
			t.Fatalf("cron status %d, want %d", w.Code, expected)
		}
	}
	trigger(until.Add(-time.Second), http.StatusNoContent)
	if q.count() != 0 {
		t.Fatal("enqueued before 09:00 JST")
	}
	q.err = errors.New("temporary enqueue failure")
	trigger(until, http.StatusServiceUnavailable)
	q.err = nil
	trigger(until.Add(time.Minute), http.StatusOK)
	trigger(until.Add(24*time.Hour), http.StatusOK)
	bot.Webhook(httptest.NewRecorder(), prodPostFixture(t, prodEventFixture()))
	if q.count() != 4 || q.names[0] != q.names[1] || q.names[1] == q.names[2] || q.names[2] == q.names[3] || q.bodies[0] != q.bodies[1] {
		t.Fatal("daily task ID or payload changed on retry or collided with a different task")
	}
	for _, uri := range q.uris {
		if uri != prodWorkerURI {
			t.Fatalf("unexpected route %q", uri)
		}
	}
	var job prodJob
	if err := json.Unmarshal([]byte(q.bodies[1]), &job); err != nil || job != (prodJob{Team: "T01", Channel: "C01", Daily: "2027-02-04"}) || q.names[1] != job.dailyTaskName() {
		t.Fatal("wrong JST cutoff or leaked input")
	}
}

func (f *prodProcessFixture) locked(_ context.Context, fn func(*prodState, func() error) error) error {
	return fn(&f.state, f.save)
}

func TestProdWorkerDelayedSummary(t *testing.T) {
	f := newProdProcess()
	m := prodWorkerClient(func(method string, _ url.Values) map[string]any {
		if method != "conversations.info" {
			t.Fatalf("unexpected API method %s", method)
		}
		return map[string]any{"ok": true, "channel": map[string]any{"id": "C01", "is_private": true, "is_member": true}}
	})
	w := &prodWorker{store: f, slack: m, queue: "trial", service: f.run}
	// A retry delivered the following day must keep the original window.
	until := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour).In(prodJST)
	f.now = until
	f.state.Counts["inside"] = prodCount{When: until.Unix() - 1, Person: "ST-A", Practice: true}
	f.state.Counts["next"] = prodCount{When: until.Unix(), Person: "ST-B", Card: true}
	bot, q := prodIngressFixture()
	bot.production.queueDaily(httptest.NewRecorder(), prodCronRequest(), until)
	deliver := func(want int) {
		t.Helper()
		req := prodTaskRequest(q.bodies[0])
		req.Header.Set("X-AppEngine-TaskName", q.names[0])
		out := httptest.NewRecorder()
		w.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("worker status %d, want %d", out.Code, want)
		}
	}
	f.summaryErr = errors.New("temporary")
	deliver(http.StatusServiceUnavailable)
	f.summaryErr = nil
	deliver(http.StatusOK)
	f.restart(t)
	deliver(http.StatusOK)
	want := recruit.Daily{From: until.Add(-24 * time.Hour), Until: until, Activities: 1, Practice: 1}
	if len(f.digests) != 1 || f.digests[0] != want || len(f.sources) != 0 || len(f.parents) != 0 {
		t.Fatalf("incorrect daily routing or duplicate: %+v", f.digests)
	}
}

func TestProdWorkerRejectDirectAndMixedDaily(t *testing.T) {
	m := prodWorkerClient(func(string, url.Values) map[string]any { t.Fatal("unsafe job reached Slack"); return nil })
	w := &prodWorker{slack: m, queue: "trial", service: prodRun{team: m.team, channel: m.channel}}
	check := func(r *http.Request, want int) {
		t.Helper()
		out := httptest.NewRecorder()
		w.ServeHTTP(out, r)
		if out.Code != want {
			t.Fatalf("worker status %d, want %d", out.Code, want)
		}
	}
	check(prodCronRequest(), http.StatusNotFound)
	job := prodJob{Team: m.team, Channel: m.channel, Daily: time.Now().UTC().Format(time.DateOnly)}
	r := queuedDailyRequest(t, job)
	r.Header.Set("X-AppEngine-TaskName", "other")
	check(r, http.StatusBadRequest)
	r = queuedDailyRequest(t, job)
	r.Header.Set("X-AppEngine-Cron", "true")
	check(r, http.StatusNotFound)
	for _, change := range []func(*prodJob){
		func(j *prodJob) { j.User, j.Text = "U01", "synthetic" },
		func(j *prodJob) { j.ReviewID = "choice" },
		func(j *prodJob) { j.Daily = "2027-02-31" },
		func(j *prodJob) { j.Daily = "" },
		func(j *prodJob) { j.Daily = time.Now().Add(48 * time.Hour).UTC().Format(time.DateOnly) },
	} {
		bad := job
		change(&bad)
		check(queuedDailyRequest(t, bad), http.StatusBadRequest)
	}
	job.Daily = time.Now().UTC().Add(-72 * time.Hour).Format(time.DateOnly)
	check(queuedDailyRequest(t, job), http.StatusNoContent)
}
