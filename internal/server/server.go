// Package server verdrahtet Konfiguration, Quelle, Overlay-Backend und das
// eingebettete versitygw-Gateway. Wird von main und den Integrationstests genutzt.
package server

import (
	"context"

	"github.com/versity/versitygw/debuglogger"
	"github.com/versity/versitygw/embedgw"

	"s3-layer-proxy/internal/config"
	"s3-layer-proxy/internal/layer"
	"s3-layer-proxy/internal/overlay"
	"s3-layer-proxy/internal/source"
)

// HealthPath ist ohne Authentifizierung erreichbar. Bucket-Namen dürfen nicht
// mit "_" beginnen, daher kollidiert der Pfad mit keinem Bucket.
const HealthPath = "/_health"

// Server bündelt die Komponenten eines laufenden Proxys.
type Server struct {
	cfg     config.Config
	Guard   *source.Guard
	Backend *overlay.Backend
}

// New baut alle Komponenten auf und öffnet den lokalen Layer, startet aber
// noch keinen Listener. Der Layer wird beim Beenden von Run geschlossen.
func New(cfg config.Config) (*Server, error) {
	store, err := layer.Open(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	guard := source.NewGuard(source.NewTransport())
	src := source.New(cfg.Source, guard)
	return &Server{cfg: cfg, Guard: guard, Backend: overlay.New(src, store, overlay.Options{
		BucketCacheTTL:  cfg.BucketCacheTTL,
		MultipartMaxAge: cfg.MultipartMaxAge,
	})}, nil
}

// Run startet das Gateway und blockiert, bis ctx beendet wird.
// embedgw erlaubt nur eine Instanz pro Prozess.
func (s *Server) Run(ctx context.Context) error {
	level := debuglogger.LevelSilent
	if s.cfg.LogLevel == "debug" {
		level = debuglogger.LevelDebug
	}
	return embedgw.RunVersityGW(ctx, s.Backend, &embedgw.Config{
		RootUserAccess:    s.cfg.AccessKey,
		RootUserSecret:    s.cfg.SecretKey,
		Region:            s.cfg.Region,
		Ports:             []string{s.cfg.Listen},
		MaxConnections:    1000,
		MaxRequests:       500,
		MultipartMaxParts: 10000,
		DisableACLs:       true,
		HealthPath:        HealthPath,
		LogLevel:          level,
		AccessLog:         s.cfg.AccessLog,
		Quiet:             s.cfg.LogLevel != "debug",
	})
}
