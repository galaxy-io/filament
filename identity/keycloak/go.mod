module github.com/galaxy-io/filament/identity/keycloak

go 1.26.4

require (
	connectrpc.com/connect v1.21.1
	github.com/coreos/go-oidc/v3 v3.21.0
	github.com/galaxy-io/filament v0.0.0
	golang.org/x/oauth2 v0.36.0
)

require (
	github.com/apache/arrow-go/v18 v18.8.0 // indirect
	github.com/galaxy-io/latchkey v0.3.0 // indirect
	github.com/go-jose/go-jose/v4 v4.1.9 // indirect
	github.com/goccy/go-json v0.10.6 // indirect
	github.com/google/flatbuffers v25.12.19+incompatible // indirect
	github.com/klauspost/cpuid/v2 v2.4.0 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	golang.org/x/exp v0.0.0-20260718201538-764159d718ef // indirect
	golang.org/x/sys v0.49.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/galaxy-io/filament => ../..
