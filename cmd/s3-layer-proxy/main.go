// s3-layer-proxy: S3-Endpoint mit lokalem Schreib-Layer vor einer nur lesend
// genutzten Quelle. Konfiguration über Umgebungsvariablen (siehe README).
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"s3-layer-proxy/internal/config"
	"s3-layer-proxy/internal/server"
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
	log.Printf("s3-layer-proxy lauscht auf %s, Quelle %s, Layer %s", cfg.Listen, cfg.Source.Endpoint, cfg.DataDir)
	if err := srv.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
