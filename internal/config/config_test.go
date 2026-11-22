package config

import (
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func minimal() map[string]string {
	return map[string]string{
		"S3LP_ACCESS_KEY":        "ak",
		"S3LP_SECRET_KEY":        "sk",
		"S3LP_SOURCE_ENDPOINT":   "http://source:8333",
		"S3LP_SOURCE_ACCESS_KEY": "sak",
		"S3LP_SOURCE_SECRET_KEY": "ssk",
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(envOf(minimal()))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":7070" || c.Region != "us-east-1" || c.DataDir != "/data" || c.LogLevel != "info" {
		t.Errorf("unerwartete Defaults: %+v", c)
	}
	if !c.Source.PathStyle || c.Source.Region != "us-east-1" {
		t.Errorf("unerwartete Source-Defaults: %+v", c.Source)
	}
	if c.MultipartMaxAge != 7*24*time.Hour || c.BucketCacheTTL != 30*time.Second {
		t.Errorf("unerwartete Dauern: %v %v", c.MultipartMaxAge, c.BucketCacheTTL)
	}
}

func TestLoadOverrides(t *testing.T) {
	m := minimal()
	m["S3LP_LISTEN"] = ":9000"
	m["S3LP_SOURCE_PATH_STYLE"] = "false"
	m["S3LP_MULTIPART_MAX_AGE"] = "1h"
	m["S3LP_LOG_LEVEL"] = "debug"
	c, err := Load(envOf(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9000" || c.Source.PathStyle || c.MultipartMaxAge != time.Hour || c.LogLevel != "debug" {
		t.Errorf("Overrides nicht übernommen: %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	m := map[string]string{
		"S3LP_SOURCE_PATH_STYLE": "vielleicht",
		"S3LP_MULTIPART_MAX_AGE": "lange",
		"S3LP_LOG_LEVEL":         "trace",
	}
	_, err := Load(envOf(m))
	if err == nil {
		t.Fatal("Fehler erwartet")
	}
	for _, want := range []string{"S3LP_ACCESS_KEY", "S3LP_SECRET_KEY", "S3LP_SOURCE_ENDPOINT",
		"S3LP_SOURCE_ACCESS_KEY", "S3LP_SOURCE_SECRET_KEY", "S3LP_SOURCE_PATH_STYLE",
		"S3LP_MULTIPART_MAX_AGE", "S3LP_LOG_LEVEL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Fehlermeldung nennt %s nicht: %v", want, err)
		}
	}
}
