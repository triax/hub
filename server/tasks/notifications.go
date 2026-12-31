package tasks

import (
	"context"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/triax/hub/server/instagramdm"
	"github.com/triax/hub/server/recruitreminder"
)

// RegisterNotifications は環境と機能ごとに承認された経路だけを登録する。
// DEV向けCronが既定サービスに届いても、本番の処理には一致させない。
func RegisterNotifications(cron chi.Router, env func(string) string) {
	service := env("GAE_SERVICE")
	if env("GAE_APPLICATION") == "" || (service != "default" && service != "dev") || env("HUB_NOTIFICATION_SERVICE") != service {
		return
	}
	prefix := ""
	if service == "dev" {
		prefix = "/dev"
	}
	register := func(mode string, paths []string, newHandler func(context.Context, func(string) string) (http.Handler, error)) {
		if mode != "check" && mode != "live" {
			return
		}
		h, err := newHandler(context.Background(), env)
		if err != nil {
			log.Print("通知ジョブの初期化失敗 ", paths[0])
		}
		for _, path := range paths {
			if mode == "check" {
				path = "/check" + path
			}
			cron.Get(prefix+path, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.EscapedPath() != "/tasks"+prefix+path ||
					r.Header.Get("X-Appengine-Cron") != "true" || len(r.Header.Values("X-Appengine-Cron")) != 1 || r.Header.Get("X-AppEngine-QueueName") != "" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if err != nil {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if prefix != "" {
					r = r.Clone(r.Context())
					r.URL.Path = "/tasks" + path
					r.URL.RawPath = ""
				}
				h.ServeHTTP(w, r)
			})
		}
	}
	register(env("HUB_DM_MODE"), []string{"/instagram-dm/sync"}, instagramdm.NewHandler)
	register(env("HUB_RECRUIT_MODE"), []string{"/recruit/week", "/recruit/meal", "/recruit/eve", "/recruit/follow", "/recruit/summary"}, recruitreminder.NewHandler)
}
