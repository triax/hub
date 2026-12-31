// Instagram DM の本番専用ジョブ。Hub 本体や開発版にはルートを設けない。
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/triax/hub/server/instagramdm"
)

func main() {
	h, err := instagramdm.NewHandler(context.Background(), os.Getenv)
	if err != nil {
		log.Fatal("instagram-dm initialization failed")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	s := http.Server{Addr: ":" + port, Handler: h, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 110 * time.Second, IdleTimeout: 65 * time.Second}
	if s.ListenAndServe() != nil {
		log.Fatal("instagram-dm server stopped")
	}
}
