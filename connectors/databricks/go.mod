module github.com/galaxy-io/filament/connectors/databricks

go 1.26.4

require (
	github.com/apache/arrow-go/v18 v18.8.0
	github.com/databricks/zerobus-sdk/go v1.10.0
	github.com/galaxy-io/filament v0.0.0
	golang.org/x/oauth2 v0.37.0
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/galaxy-io/latchkey v0.5.0 // indirect
	github.com/galaxy-io/modules/secret v0.4.0 // indirect
	github.com/goccy/go-json v0.10.6 // indirect
	github.com/google/flatbuffers v25.12.19+incompatible // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.4.0 // indirect
	github.com/pierrec/lz4/v4 v4.1.30 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	golang.org/x/exp v0.0.0-20260718201538-764159d718ef // indirect
	golang.org/x/sys v0.49.0 // indirect
)

replace github.com/galaxy-io/filament => ../..
