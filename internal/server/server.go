// Package server wires up configuration, source, overlay backend and the
// embedded versitygw gateway. Used by main and by the integration tests.
package server

import (
	"context"

	"github.com/versity/versitygw/debuglogger"
	"github.com/versity/versitygw/embedgw"

	"github.com/bjalbor/s3-layer-proxy/internal/config"
	"github.com/bjalbor/s3-layer-proxy/internal/layer"
	"github.com/bjalbor/s3-layer-proxy/internal/overlay"
	"github.com/bjalbor/s3-layer-proxy/internal/source"
)

// HealthPath is reachable without authentication. Bucket names must not
// start with "_", so the path cannot collide with a bucket.
const HealthPath = "/_health"

// Server bundles the components of a running proxy.
type Server struct {
	cfg     config.Config
	Guard   *source.Guard
	Backend *overlay.Backend
}

// New builds all components and opens the local layer, but does not start a
// listener yet. The layer is closed when Run returns.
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

// Run starts the gateway and blocks until ctx is done.
// embedgw allows only one instance per process.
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
