package main

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/galaxy-io/filament/webhooks/inbox"
)

func openTestInbox(t *testing.T) *inbox.Inbox {
	t.Helper()
	srv, err := server.NewServer(&server.Options{DontListen: true, JetStream: true, StoreDir: t.TempDir(), NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server did not start")
	}
	conn, err := nats.Connect("", nats.InProcessServer(srv))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	i, err := inbox.Open(t.Context(), js, inbox.Config{MaxBytes: 1 << 20, MaxMsgSize: 1 << 16, Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func acceptDelivery(t *testing.T, ctx context.Context, i *inbox.Inbox, endpoint, id string) uint64 {
	t.Helper()
	receipt, err := i.Accept(ctx, inbox.Delivery{Tenant: "tenant", Endpoint: endpoint, Resource: "rows", ProviderDeliveryID: id, Body: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	return receipt.Sequence
}

// The newest delivery is purged while an older one waits for a pipeline, and
// nothing arrives after that. Later sweeps must still run.
func TestInboxPurgeRunsAfterNewestDeliveryIsPurged(t *testing.T) {
	ctx := t.Context()
	i := openTestInbox(t)
	acceptDelivery(t, ctx, i, "paused", "a")
	read := acceptDelivery(t, ctx, i, "running", "b")
	releases := []inbox.Release{{Tenant: "tenant", Endpoint: "paused"}, {Tenant: "tenant", Endpoint: "running", Through: read}}

	later := time.Now().Add(time.Hour)
	aged := inbox.Policy{Cutoff: later, HoldCutoff: later.Add(-24 * time.Hour)}
	result, err := i.Purge(ctx, aged, releases)
	if err != nil || result.Purged != 1 || result.OldestEndpoint.Endpoint != "paused" {
		t.Fatalf("first sweep = %+v, %v, want the read delivery purged", result, err)
	}
	if result, err = i.Purge(ctx, aged, releases); err != nil || result.Purged != 0 || result.OldestEndpoint.Endpoint != "paused" {
		t.Fatalf("second sweep = %+v, %v, want the unread delivery still waiting", result, err)
	}
	result, err = i.Purge(ctx, inbox.Policy{Cutoff: later, HoldCutoff: later}, releases)
	if err != nil || result.Expired != 1 || len(result.ExpiredEndpoints) != 1 {
		t.Fatalf("sweep past the hold = %+v, %v, want the unread delivery dropped", result, err)
	}
}
