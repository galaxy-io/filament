package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/galaxy-io/filament"
	webhooksource "github.com/galaxy-io/filament/connectors/webhook"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/webhooks"
	"github.com/galaxy-io/filament/webhooks/inbox"
)

func embeddedNATS(t *testing.T) *nats.Conn {
	t.Helper()
	server, err := natsserver.NewServer(&natsserver.Options{
		DontListen: true, JetStream: true, StoreDir: t.TempDir(), MaxPayload: standaloneNATSMaxPayload,
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("embedded NATS did not start")
	}
	conn, err := nats.Connect("", nats.InProcessServer(server))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	return conn
}

var testWebhookConfig = standaloneWebhookConfig{
	enabled:     true,
	inbox:       inbox.Config{MaxBytes: 8 << 20, MaxMsgSize: 2 << 20, Replicas: 1},
	maxInFlight: 2,
}

func TestStandaloneWebhooksUseEmbeddedInbox(t *testing.T) {
	ctx := context.Background()
	i, retention, err := openStandaloneWebhooks(ctx, embeddedNATS(t), testWebhookConfig)
	if err != nil || i == nil || retention == nil {
		t.Fatalf("open standalone webhooks: %v", err)
	}
	base := registry.NewSources()
	base.Register("webhook", func() filament.Source { return webhooksource.New() })
	source, err := standaloneSources(base, i).Resolve("webhook")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Configure(ctx, filament.NewConfig(nil)); err != nil {
		t.Fatalf("source could not use embedded inbox: %v", err)
	}
}

type framerEndpoint struct{ resolved webhooks.Resolved }

func (e framerEndpoint) Resolve(context.Context, string) (webhooks.Resolved, error) {
	return e.resolved, nil
}

type receipts struct {
	*inbox.Inbox
	accepted []inbox.Receipt
}

func (r *receipts) Accept(ctx context.Context, d inbox.Delivery) (inbox.Receipt, error) {
	receipt, err := r.Inbox.Accept(ctx, d)
	r.accepted = append(r.accepted, receipt)
	return receipt, err
}

// bodyThenID is the hmac profile as a Framer form signs: the raw body followed
// directly by a delivery ID sent in a header, with no timestamp.
const bodyThenID = `{"signature":{"header":"Framer-Signature","prefix":"sha256="},"signed":"{body}{delivery_id}","delivery_id":{"header":"Framer-Webhook-Submission-Id"}}`

// A sender with no timestamp relies on its delivery ID for replay protection.
// It retries until it gets a 2xx, with the same delivery ID and bytes, so the
// inbox returns the original receipt and keeps one message.
func TestWebhookRetryIsStoredOnce(t *testing.T) {
	ctx := context.Background()
	i, _, err := openStandaloneWebhooks(ctx, embeddedNATS(t), testWebhookConfig)
	if err != nil {
		t.Fatal(err)
	}
	const (
		source     = "6f1c1f56-4bb6-4a8e-9c2f-0a4c9a3f1b11"
		key        = "framer-signing-key-0123456789abcdef"
		body       = `{"name":"Ada Lovelace","email":"ada@example.com"}`
		submission = "5f0c2a4e-8b1d-4c3e-9a7f-2d6b1e0c9f13"
	)
	box := &receipts{Inbox: i}
	receiver := &webhooks.Receiver{
		Endpoints: framerEndpoint{webhooks.Resolved{
			Endpoint: webhooks.Endpoint{
				Tenant: filament.DefaultTenantID, SourceID: source,
				Verifier: webhooks.HMAC, VerifierParams: json.RawMessage(bodyThenID),
				Enabled: true, Accepting: true, Resources: []string{"contact_form"},
				SuccessStatus: http.StatusAccepted,
			},
			Keys: [][]byte{[]byte(key)},
		}},
		Inbox: box,
	}
	mux := http.NewServeMux()
	receiver.Mount(mux)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(body + submission))
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	for range 2 {
		r := httptest.NewRequest(http.MethodPost, webhooks.Path+source+"/contact_form", strings.NewReader(body))
		r.Header.Set("Framer-Signature", signature)
		r.Header.Set("Framer-Webhook-Submission-Id", submission)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", w.Code)
		}
	}
	if len(box.accepted) != 2 || box.accepted[1].DeliveryID != box.accepted[0].DeliveryID ||
		box.accepted[1].Sequence != box.accepted[0].Sequence {
		t.Fatalf("receipts = %+v, want the retry to return the original", box.accepted)
	}
	messages, _, err := i.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if messages != 1 {
		t.Fatalf("inbox holds %d messages, want 1", messages)
	}
}
