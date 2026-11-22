// Package config liest die Konfiguration aus Umgebungsvariablen (Präfix S3LP_).
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Source beschreibt die Verbindung zur Quelle (nur lesend genutzt).
type Source struct {
	Endpoint  string
	AccessKey string
	SecretKey string
	Region    string
	PathStyle bool
}

// Config ist die vollständige Laufzeitkonfiguration.
type Config struct {
	Listen    string
	AccessKey string
	SecretKey string
	Region    string
	DataDir   string
	LogLevel  string
	AccessLog string // leer = aus, "stdout"/"stderr" oder Dateipfad

	MultipartMaxAge time.Duration
	BucketCacheTTL  time.Duration

	Source Source
}

// Load liest die Konfiguration über getenv (in Tests austauschbar).
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	str := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	required := func(key string) string {
		v := str(key, "")
		if v == "" {
			errs = append(errs, fmt.Errorf("%s fehlt", key))
		}
		return v
	}
	boolean := func(key string, def bool) bool {
		v := str(key, "")
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: ungültiger Wahrheitswert %q", key, v))
		}
		return b
	}
	duration := func(key string, def time.Duration) time.Duration {
		v := str(key, "")
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("%s: ungültige Dauer %q", key, v))
		}
		return d
	}

	c := Config{
		Listen:          str("S3LP_LISTEN", ":7070"),
		AccessKey:       required("S3LP_ACCESS_KEY"),
		SecretKey:       required("S3LP_SECRET_KEY"),
		Region:          str("S3LP_REGION", "us-east-1"),
		DataDir:         str("S3LP_DATA_DIR", "/data"),
		LogLevel:        str("S3LP_LOG_LEVEL", "info"),
		AccessLog:       str("S3LP_ACCESS_LOG", ""),
		MultipartMaxAge: duration("S3LP_MULTIPART_MAX_AGE", 7*24*time.Hour),
		BucketCacheTTL:  duration("S3LP_BUCKET_CACHE_TTL", 30*time.Second),
		Source: Source{
			Endpoint:  required("S3LP_SOURCE_ENDPOINT"),
			AccessKey: required("S3LP_SOURCE_ACCESS_KEY"),
			SecretKey: required("S3LP_SOURCE_SECRET_KEY"),
			Region:    str("S3LP_SOURCE_REGION", "us-east-1"),
			PathStyle: boolean("S3LP_SOURCE_PATH_STYLE", true),
		},
	}
	if c.LogLevel != "info" && c.LogLevel != "debug" {
		errs = append(errs, fmt.Errorf("S3LP_LOG_LEVEL: erlaubt sind info und debug, nicht %q", c.LogLevel))
	}
	if err := errors.Join(errs...); err != nil {
		return Config{}, fmt.Errorf("konfiguration ungültig: %w", err)
	}
	return c, nil
}

// FromEnv liest die Konfiguration aus der Prozessumgebung.
func FromEnv() (Config, error) { return Load(os.Getenv) }
