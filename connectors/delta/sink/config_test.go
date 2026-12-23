package delta

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

func TestParseStorage(t *testing.T) {
	tests := []struct {
		name string
		cfg  map[string]any
		want string // error text, or empty
	}{
		{name: "s3 default auth", cfg: map[string]any{"bucket": "b"}},
		{name: "s3 keys", cfg: map[string]any{"storage": "s3", "bucket": "b", "auth_method": "iam_credentials", "access_key_id": "k", "secret_access_key": "s"}},
		{name: "s3 keys without method", cfg: map[string]any{"storage": "s3", "bucket": "b", "access_key_id": "k"}, want: "require auth_method"},
		{name: "s3 missing secret", cfg: map[string]any{"storage": "s3", "bucket": "b", "auth_method": "iam_credentials", "access_key_id": "k"}, want: "required"},
		{name: "s3 no bucket", cfg: map[string]any{"storage": "s3"}, want: "bucket is required"},
		{name: "gcs", cfg: map[string]any{"storage": "gcs", "bucket": "b"}},
		{name: "gcs no bucket", cfg: map[string]any{"storage": "gcs"}, want: "bucket is required"},
		{name: "local", cfg: map[string]any{"storage": "local", "directory": "/data/lake"}},
		{name: "local relative", cfg: map[string]any{"storage": "local", "directory": "lake"}, want: "absolute"},
		{name: "unknown", cfg: map[string]any{"storage": "azure"}, want: "unsupported storage"},
		{name: "unknown auth", cfg: map[string]any{"bucket": "b", "auth_method": "sso"}, want: "unsupported auth_method"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseStorage(filament.NewConfig(tt.cfg))
			if tt.want == "" && err != nil {
				t.Fatal(err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	cfg, err := parseStorage(filament.NewConfig(map[string]any{"bucket": "b", "endpoint": "http://minio:9000"}))
	if err != nil || !cfg.pathStyle {
		t.Fatalf("a custom endpoint defaults to path style: %+v %v", cfg, err)
	}
	cfg, err = parseStorage(filament.NewConfig(map[string]any{"bucket": "b", "endpoint": "http://minio:9000", "path_style": false}))
	if err != nil || cfg.pathStyle {
		t.Fatalf("path_style false wins: %+v %v", cfg, err)
	}
}

func TestParsePrefix(t *testing.T) {
	for in, want := range map[string]string{"": "", "lake": "lake", "/lake/sales/": "lake/sales"} {
		got, err := parsePrefix(filament.NewConfig(map[string]any{"prefix": in}))
		if err != nil || got != want {
			t.Errorf("%q = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"lake/../x", "a//b", "./a", "orders..", "a\tb", "__0x61__", "x__0x2e__y"} {
		if _, err := parsePrefix(filament.NewConfig(map[string]any{"prefix": in})); err == nil {
			t.Errorf("%q: want an error", in)
		}
	}
}

func TestEpochBoundary(t *testing.T) {
	s := New()
	b, err := s.EpochBoundary(filament.NewConfig(nil))
	if err != nil || b.MaxWait != time.Minute || b.MaxAge != time.Minute || b.MaxBytes != epochBytes {
		t.Fatalf("default = %+v, %v", b, err)
	}
	b, err = s.EpochBoundary(filament.NewConfig(map[string]any{"commit_interval": "10s"}))
	if err != nil || b.MaxWait != 10*time.Second {
		t.Fatalf("10s = %+v, %v", b, err)
	}
	if _, err := s.EpochBoundary(filament.NewConfig(map[string]any{"commit_interval": "-1s"})); err == nil {
		t.Fatal("a negative interval: want an error")
	}
}

func TestTestConnection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := New()
	if err := s.TestConnection(ctx, filament.NewConfig(map[string]any{"storage": "local", "directory": dir, "prefix": "lake"})); err != nil {
		t.Fatal(err)
	}
	if err := s.TestConnection(ctx, filament.NewConfig(map[string]any{"storage": "local", "directory": dir + "/missing"})); err == nil {
		t.Fatal("a missing directory: want an error")
	}
}
