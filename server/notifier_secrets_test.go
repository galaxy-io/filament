package server

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/modules/secret"

	secretdatastore "github.com/galaxy-io/modules/secret/datastore"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/internal/notifier/webhook"
)

// "A notifier accepts only its own managed refs." Otherwise a caller who
// may update one pipeline could name a connection's credential, which a
// read returns, and delete it with the notifier.
func TestNotifierRefusesAnotherResourcesSecret(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	t.Cleanup(func() { _ = store.Close() })
	secrets, err := secretdatastore.New(sqlite.NewSecretStore(store.DB()), filament.SecretScope, "test", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	api := New(nil, store, nil, nil, WithSecrets(secrets))
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "p1", TenantId: string(filament.DefaultTenantID), Name: "p1"}); err != nil {
		t.Fatal(err)
	}
	connectionRef := filament.ConnectionSecretPrefix + string(filament.DefaultTenantID) + "/c1/password/r1"
	if err := secrets.Write(ctx, connectionRef, secret.Secret{Tenant: string(filament.DefaultTenantID), Value: []byte("hunter2")}); err != nil {
		t.Fatal(err)
	}
	input := func(refs map[string]string, headers map[string]any) *ingestionv1.NotifierInput {
		cfg := map[string]any{"url": "https://example.com/hook"}
		if headers != nil {
			cfg[webhook.HeadersField] = headers
		}
		config, err := structpb.NewStruct(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return &ingestionv1.NotifierInput{
			Name: "hook", NotificationType: ingestionv1.NotificationType_NOTIFICATION_TYPE_WEBHOOK, IsEnabled: true,
			Events: []ingestionv1.NotifierEvent{ingestionv1.NotifierEvent_NOTIFIER_EVENT_RUN_FAILED}, Config: config, SecretRefs: refs,
		}
	}

	_, err = api.CreatePipelineNotifier(testCtx(), connect.NewRequest(&ingestionv1.CreatePipelineNotifierRequest{
		PipelineId: "p1", Notifier: input(map[string]string{webhook.HeadersField: connectionRef}, nil),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a notifier naming a connection's secret: %v, want invalid argument", err)
	}
	if _, err := secrets.Read(ctx, connectionRef); err != nil {
		t.Fatalf("the connection's secret after the refused notifier: %v", err)
	}

	created, err := api.CreatePipelineNotifier(testCtx(), connect.NewRequest(&ingestionv1.CreatePipelineNotifierRequest{
		PipelineId: "p1", Notifier: input(nil, map[string]any{"X-Key": "v"}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	own := created.Msg.GetNotifier()
	update := func(refs map[string]string) error {
		_, err := api.UpdatePipelineNotifier(testCtx(), connect.NewRequest(&ingestionv1.UpdatePipelineNotifierRequest{
			PipelineId: "p1", NotifierId: own.GetId(), Notifier: input(refs, nil),
		}))
		return err
	}
	if err := update(own.GetSecretRefs()); err != nil {
		t.Errorf("an update keeping the notifier's own refs: %v", err)
	}
	if err := update(map[string]string{webhook.HeadersField: connectionRef}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an update naming a connection's secret: %v, want invalid argument", err)
	}

	// Another notifier's secret is not this one's either.
	other, err := api.CreatePipelineNotifier(testCtx(), connect.NewRequest(&ingestionv1.CreatePipelineNotifierRequest{
		PipelineId: "p1", Notifier: input(nil, map[string]any{"X-Key": "w"}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := update(other.Msg.GetNotifier().GetSecretRefs()); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an update naming another notifier's secret: %v, want invalid argument", err)
	}
}

// A notifier saved before refs were checked may hold another resource's
// secret ref. Deleting it deletes only its own secrets.
func TestDeletingANotifierKeepsAnotherResourcesSecret(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	t.Cleanup(func() { _ = store.Close() })
	secrets, err := secretdatastore.New(sqlite.NewSecretStore(store.DB()), filament.SecretScope, "test", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	api := New(nil, store, nil, nil, WithSecrets(secrets))
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "p1", TenantId: string(filament.DefaultTenantID), Name: "p1"}); err != nil {
		t.Fatal(err)
	}
	connectionRef := filament.ConnectionSecretPrefix + string(filament.DefaultTenantID) + "/c1/password/r1"
	if err := secrets.Write(ctx, connectionRef, secret.Secret{Tenant: string(filament.DefaultTenantID), Value: []byte("hunter2")}); err != nil {
		t.Fatal(err)
	}
	config, err := structpb.NewStruct(map[string]any{"url": "https://example.com/hook"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateNotifier(ctx, &ingestionv1.Notifier{
		Id: "n1", TenantId: string(filament.DefaultTenantID), PipelineId: "p1", Name: "legacy",
		NotificationType: ingestionv1.NotificationType_NOTIFICATION_TYPE_WEBHOOK, IsEnabled: true,
		Events: []ingestionv1.NotifierEvent{ingestionv1.NotifierEvent_NOTIFIER_EVENT_RUN_FAILED},
		Config: config, SecretRefs: map[string]string{webhook.HeadersField: connectionRef},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.DeletePipelineNotifier(testCtx(), connect.NewRequest(&ingestionv1.DeletePipelineNotifierRequest{PipelineId: "p1", NotifierId: "n1"})); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Read(ctx, connectionRef); err != nil {
		t.Errorf("the connection's secret after deleting the notifier: %v", err)
	}
}
