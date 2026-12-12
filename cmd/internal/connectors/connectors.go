// Package connectors registers every connector shipped in the filament
// services. Enable the full set with a single blank import.
package connectors

import (
	// Each blank import registers that connector's sources and sinks with
	// the default registry from init().
	_ "github.com/galaxy-io/filament/connectors/alchemy"
	_ "github.com/galaxy-io/filament/connectors/appstoreconnect"
	_ "github.com/galaxy-io/filament/connectors/bigquery"
	_ "github.com/galaxy-io/filament/connectors/clickhouse"
	_ "github.com/galaxy-io/filament/connectors/http"
	_ "github.com/galaxy-io/filament/connectors/hubspot"
	_ "github.com/galaxy-io/filament/connectors/iceberg"
	_ "github.com/galaxy-io/filament/connectors/kafka"
	_ "github.com/galaxy-io/filament/connectors/meilisearch"
	_ "github.com/galaxy-io/filament/connectors/mysql"
	_ "github.com/galaxy-io/filament/connectors/nats"
	_ "github.com/galaxy-io/filament/connectors/object"
	_ "github.com/galaxy-io/filament/connectors/postgres"
	_ "github.com/galaxy-io/filament/connectors/rabbitmq"
	_ "github.com/galaxy-io/filament/connectors/redshift"
	_ "github.com/galaxy-io/filament/connectors/sample"
	_ "github.com/galaxy-io/filament/connectors/snowflake"
	_ "github.com/galaxy-io/filament/connectors/sqlserver"
	_ "github.com/galaxy-io/filament/connectors/stdout"
)
