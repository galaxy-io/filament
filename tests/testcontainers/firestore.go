//go:build integration || e2e

package testcontainers

import (
	"context"
	"fmt"
	"testing"

	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// FirestoreEmulator holds an ephemeral Cloud Firestore emulator.
type FirestoreEmulator struct {
	Container tc.Container
	// Host is the emulator's host:port, the value of FIRESTORE_EMULATOR_HOST.
	Host string
}

// FirestoreEmulatorContainer starts the Firestore emulator (image from
// FIRESTORE_EMULATOR_IMAGE) and registers cleanup. Clients reach it by
// setting FIRESTORE_EMULATOR_HOST to Host; the emulator accepts any project ID.
func FirestoreEmulatorContainer(t testing.TB) *FirestoreEmulator {
	t.Helper()
	ctx := context.Background()

	ctr, err := tc.GenericContainer(ctx, tc.GenericContainerRequest{
		ProviderType: providerType(t),
		ContainerRequest: tc.ContainerRequest{
			Image:        Image(t, "FIRESTORE_EMULATOR_IMAGE"),
			ExposedPorts: []string{"8080/tcp"},
			Cmd:          []string{"gcloud", "emulators", "firestore", "start", "--host-port=0.0.0.0:8080"},
			WaitingFor:   wait.ForLog("Dev App Server is now running"),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start firestore emulator: %v", err)
	}
	cleanupContainer(t, "firestore", ctr)

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatalf("firestore emulator host: %v", err)
	}
	port, err := ctr.MappedPort(ctx, "8080")
	if err != nil {
		t.Fatalf("firestore emulator port: %v", err)
	}
	return &FirestoreEmulator{Container: ctr, Host: fmt.Sprintf("%s:%s", host, port.Port())}
}
