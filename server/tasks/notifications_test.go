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
			env := map[string]string{"GAE_APPLICATION": "test", "GAE_SERVICE": service, "HUB_NOTIFICATION_SERVICE": service, "HUB_DM_MODE": "check", "HUB_RECRUIT_MODE": "live"}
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
			for _, path := range []string{"/instagram-dm/sync", "/recruit/week", "/recruit/meal", "/recruit/eve", "/recruit/follow", "/recruit/summary"} {
				// 設定が欠けていても既存ジョブは稼働し、外部への通信は発生しない。
				check(normal+path, cron, 503)
				check(other+path, cron, 404)
				check(normal+path, "X-AppEngine-QueueName", 403)
			}
			check("/tasks/existing", cron, 204)
			env["HUB_DM_MODE"] = "off"
			h = router()
			check(normal+"/instagram-dm/sync", cron, 404)
			check(normal+"/recruit/week", cron, 503)
			env["HUB_NOTIFICATION_SERVICE"] = "other"
			h = router()
			check(normal+"/recruit/week", cron, 404)
		})
	}
}
