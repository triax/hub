package tasks

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/triax/hub/server/filters"
)

func TestNotificationBoundary(t *testing.T) {
	for _, service := range []string{"default", "dev"} {
		t.Run(service, func(t *testing.T) {
			env := map[string]string{"GAE_APPLICATION": "test", "GAE_SERVICE": service, "HUB_NOTIFICATION_SERVICE": service, "HUB_DM_MODE": "live", "HUB_RECRUIT_MODE": "live"}
			router := func() http.Handler {
				root, cron := chi.NewRouter(), chi.NewRouter()
				cron.Use(filters.RequireGAECron)
				RegisterNotifications(cron, func(key string) string { return env[key] })
				cron.Get("/existing", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
				root.Mount("/tasks", cron)
				return root
			}
			normal, other := "/tasks", "/tasks/dev"
			if service == "dev" {
				normal, other = other, normal
			}
			h := router()
			check := func(path, header string, want int) {
				t.Helper()
				r := httptest.NewRequest("GET", path, nil)
				r.Header.Set(header, "true")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != want {
					t.Errorf("%s %s: %d", path, header, w.Code)
				}
			}
			const cron = "X-Appengine-Cron"
			paths := []string{"/recruit/instagram-dm/sync", "/recruit/remind/week", "/recruit/remind/meal", "/recruit/remind/eve", "/recruit/remind/follow", "/recruit/summary"}
			for _, path := range paths {
				// 設定が欠けていても既存ジョブは稼働し、外部への通信は発生しない。
				check(normal+path, cron, 503)
				// 旧配信版に新しい確認用Cronが先に届いても処理を開始しない。
				check(normal+"/check"+path, cron, 404)
				check(other+path, cron, 404)
				check(normal+path, "X-AppEngine-QueueName", 403)
			}
			for _, old := range []string{"/instagram-dm/sync", "/recruit/week", "/recruit/meal", "/recruit/eve", "/recruit/follow", "/recruit/remind/summary"} {
				check(normal+old, cron, 404)
			}
			check("/tasks/existing", cron, 204)
			env["HUB_DM_MODE"], env["HUB_RECRUIT_MODE"] = "check", "check"
			h = router()
			for _, path := range paths {
				check(normal+path, cron, 404)
				check(normal+"/check"+path, cron, 503)
				check(other+"/check"+path, cron, 404)
				check(normal+"/check"+path, "X-AppEngine-QueueName", 403)
			}
			env["HUB_RECRUIT_MODE"] = "live"
			env["HUB_DM_MODE"] = "off"
			h = router()
			check(normal+"/recruit/instagram-dm/sync", cron, 404)
			check(normal+"/check/recruit/instagram-dm/sync", cron, 404)
			check(normal+"/recruit/remind/week", cron, 503)
			env["HUB_NOTIFICATION_SERVICE"] = "other"
			h = router()
			check(normal+"/recruit/remind/week", cron, 404)
		})
	}
}
