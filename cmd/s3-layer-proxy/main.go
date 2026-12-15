// s3-layer-proxy: S3 endpoint with a local write layer in front of a source
// that is only ever read. Configured via environment variables (see README).
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/bjalbor/s3-layer-proxy/internal/config"
	"github.com/bjalbor/s3-layer-proxy/internal/server"
)

func main() {
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("s3-layer-proxy listening on %s, source %s, layer %s", cfg.Listen, cfg.Source.Endpoint, cfg.DataDir)
	if err := srv.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
