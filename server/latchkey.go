package server

import (
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/galaxy-io/latchkey"
	authv1 "github.com/galaxy-io/modules/identity/auth/v1"

	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	metricsv1 "github.com/galaxy-io/filament/api/metrics/v1"
)

// LatchkeyDomain names Filament's domain in Latchkey.
const LatchkeyDomain = "filament"

// LatchkeyServices are the Connect services the server mounts, each
// registered with Latchkey.
func LatchkeyServices() []protoreflect.ServiceDescriptor {
	return []protoreflect.ServiceDescriptor{
		ingestionv1.File_ingestion_v1_service_proto.Services().ByName("IngestionService"),
		metricsv1.File_metrics_v1_metrics_proto.Services().ByName("MetricsService"),
		authv1.File_auth_v1_service_proto.Services().ByName("AuthService"),
	}
}

// NewLatchkeyRegistration compiles the annotations on LatchkeyServices for
// the build's version. An error lists every wrong annotation.
func NewLatchkeyRegistration(version string) (*latchkey.Registration, error) {
	return latchkey.NewRegistration(LatchkeyDomain, version, LatchkeyServices())
}
