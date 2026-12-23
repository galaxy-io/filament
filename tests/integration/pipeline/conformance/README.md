# Conformance checks

Run `go test ./cmd/internal/connectors -run TestConnectorConformanceMatrix`
for the registered source and sink profiles. The matrix checks the landed
schema and applies a batch of ordinary and null values under enforcement.
Run `go test -tags integration ./tests/integration/pipeline/conformance`
for the Postgres and MySQL round trips with disposable containers.

## Synthetic scale checks

Run these benchmarks separately on an otherwise idle machine. Both verify
their totals and report cumulative allocations per operation. Allocated
bytes do not measure peak resident memory.

```sh
go test ./pipeline -run '^$' -bench '^BenchmarkConformancePipeline$' -benchmem -benchtime=1000x -count=1
go test ./internal/modules/tracker -run '^$' -bench '^BenchmarkConformanceTracker$' -benchmem -benchtime=2x -count=3
```

The pipeline benchmark processes 100,000 rows per operation in batches of
1,000. The ten cases above process a billion rows in aggregate. Each
operation starts a fresh pipeline with one or four writers. It includes
Arrow construction, plan compilation, integrity checks and an in-process
event callback. The sink verifies the checksum and discards the batch.

| Case | Work |
|---|---|
| Baseline | Omit the stage to measure the underlying pipeline |
| Identity | Compile a plan with no steps |
| Compatible | Check values and convert text decimals to decimal128 without loss |
| Sparse | Alter four fields on every hundredth row |
| Dense | Alter four fields on every row |

Affected rows require text truncation, decimal rounding, a null for NaN
and timestamp precision reduction. The benchmark checks all four counters.

The tracker benchmark delivers 4,096 pairs of cumulative conformance and
write events per operation across 1, 64 or 512 resources. It advances a
simulated clock by one second every 1,024 batches and flushes remaining
progress to in-memory SQLite. It checks persisted record and alteration
totals. Neither benchmark measures broker throughput or remote storage.

## Warehouse catalogs

The optional checks read a table definition and apply a plan locally. They
do not create tables, read rows or write to the warehouse. Use a test table
with a nullable `amount` column declared as `DECIMAL(10,2)` or its equivalent.
Set the table variable to the unqualified table name. Unconfigured checks skip.

| Provider | Table variable | Connection |
|---|---|---|
| BigQuery | `FILAMENT_TEST_BIGQUERY_TABLE` | `FILAMENT_TEST_BIGQUERY_PROJECT`, `FILAMENT_TEST_BIGQUERY_DATASET` and Application Default Credentials |
| Redshift | `FILAMENT_TEST_REDSHIFT_TABLE` | `FILAMENT_TEST_REDSHIFT_DSN` and `FILAMENT_TEST_REDSHIFT_SCHEMA` |
| Snowflake | `FILAMENT_TEST_SNOWFLAKE_TABLE` | `FILAMENT_TEST_SNOWFLAKE_DSN` including database and schema |
| Zerobus | `FILAMENT_TEST_ZEROBUS_TABLE` | `DBZ_WORKSPACE_URL`, `DBZ_ZEROBUS_ENDPOINT`, `DBZ_CLIENT_ID`, `DBZ_CLIENT_SECRET`, `DBZ_CATALOG` and `DBZ_SCHEMA` |

```sh
go test -tags integration -count=1 -v -run TestLiveCatalogConformance ./connectors/bigquery/sink ./connectors/redshift/sink ./connectors/snowflake/sink ./connectors/databricks/zerobus
```
