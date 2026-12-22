package snowflake

import (
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
	"github.com/galaxy-io/filament/connectors/snowflake/internal/connection"
	"github.com/galaxy-io/filament/rowmodel"
)

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		return columnType(f)
	})
}

func TestSessionTimezone(t *testing.T) {
	for _, key := range []string{"timezone", "TIMEZONE", "TimeZone", "TIMEZONE=Asia%2FTokyo&timezone"} {
		cfg, err := connection.Resolve(filament.NewConfig(map[string]any{
			"connection_method": "url",
			"dsn":               "user:pass@account/db/schema?warehouse=wh&QUERY_TAG=test&" + key + "=America%2FNew_York",
		}))
		if err != nil {
			t.Fatal(err)
		}
		params := utcParams(cfg.DriverConfig.Params)
		if len(params) != 2 || params["TIMEZONE"] == nil || *params["TIMEZONE"] != "UTC" || params["QUERY_TAG"] == nil || *params["QUERY_TAG"] != "test" {
			t.Fatalf("unexpected parameters for %s: %v", key, params)
		}
	}
}

func TestDescribeColumn(t *testing.T) {
	var d conform.Destination
	for _, typ := range []string{"VARCHAR(20000000)", "NUMBER(12, 3)", "TIMESTAMP_TZ(3)", "BINARY(9000000)", "VECTOR(FLOAT, 3)", "VARCHAR(16777216) COLLATE 'fr'"} {
		if err := describeColumn(&d, dbprofile.Column{Name: typ}, typ); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.Fields) != 6 || d.Fields[5].Length != 16777216 || d.Fields[4].Native != "VECTOR" {
		t.Fatal(d.Fields)
	}
	if err := describeColumn(&d, dbprofile.Column{Name: "bad"}, "NUMBER(bad)"); err == nil {
		t.Fatal("accepted malformed numeric metadata")
	}
	if d.Fields[0].Length != 20000000 || d.Fields[1].Precision != 12 || d.Fields[1].Scale != 3 || d.Fields[2].Resolution != 1000 || d.Fields[3].Length != 9000000 {
		t.Fatal(d.Fields)
	}
}
