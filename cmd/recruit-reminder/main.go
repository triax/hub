// Command recruit-reminder runs the isolated outbound reminder service.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/triax/hub/server/recruitreminder"
)

func main() {
	handler, err := recruitreminder.NewHandler(context.Background(), os.Getenv)
	if err != nil {
		log.Fatal("reminder service configuration or initialization failed")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	server := &http.Server{
		Addr: ":" + port, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout: 6 * time.Minute, IdleTimeout: 65 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		log.Fatal("reminder service stopped")
	}
}
