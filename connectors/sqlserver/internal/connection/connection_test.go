package connection

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestResolveRejectsMalformedQueryParameter(t *testing.T) {
	cfg := filament.NewConfig(map[string]any{"dsn": "sqlserver://sa:s3cret@db:1433?database=app%ZZ"})
	_, err := SQLServer.Resolve(cfg)
	if err == nil {
		t.Fatal("a malformed database parameter must fail rather than fall back to the login's default database")
	}
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "%ZZ") {
		t.Fatalf("error quotes the DSN: %v", err)
	}

	ok, err := SQLServer.Resolve(filament.NewConfig(map[string]any{"dsn": "sqlserver://sa:s3cret@db:1433?database=app"}))
	if err != nil || ok.Database != "app" {
		t.Fatalf("valid DSN = %+v, %v", ok, err)
	}
}
