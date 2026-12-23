package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"github.com/galaxy-io/modules/secret"
	"github.com/galaxy-io/modules/secret/datastore"

	"github.com/galaxy-io/filament"
	datastorepostgres "github.com/galaxy-io/filament/datastore/postgres"
)

func TestSecretStoreRoundTrip(t *testing.T) {
	const tenantID = "11111111-1111-4111-8111-111111111111"
	dsn := os.Getenv("FILAMENT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILAMENT_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	db, err := datastorepostgres.NewSQLDB(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := datastorepostgres.Migrate(db); err != nil {
		t.Fatal(err)
	}
	pool, err := datastorepostgres.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "DELETE FROM secrets"); err != nil {
		t.Fatal(err)
	}
	if err := datastorepostgres.New(pool).EnsureTenant(ctx, tenantID, "Tenant A"); err != nil {
		t.Fatal(err)
	}
	store := datastorepostgres.NewSecretStore(pool)
	k1, k2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	p, err := datastore.New(store, filament.SecretScope, "test-key-v1", k1)
	if err != nil {
		t.Fatal(err)
	}
	ref := filament.SecretScope.Ref(tenantID, "c1", "dsn", "v1")
	original := secret.Secret{Tenant: tenantID, Value: []byte("postgres://user:pw@host/db"), Meta: map[string]string{"rotated": "2026-01-01"}}
	if err := p.Write(ctx, ref, original); err != nil {
		t.Fatal(err)
	}
	got, err := p.Read(ctx, ref)
	if err != nil || string(got.Value) != string(original.Value) || got.Meta["rotated"] != "2026-01-01" || got.Tenant != tenantID {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	original.Value = []byte("rotated")
	if err := p.RotateSecret(ctx, ref, original); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Read(ctx, ref); err != nil || string(got.Value) != "rotated" {
		t.Fatal("rotation not persisted")
	}
	wrong := original
	wrong.Tenant = "22222222-2222-4222-8222-222222222222"
	if err := p.RotateSecret(ctx, ref, wrong); err == nil {
		t.Fatal("rotation crossed tenant boundary")
	}

	next, err := datastore.New(store, filament.SecretScope, "test-key-v2", k2, datastore.WithDecryptKeys(map[string][]byte{"test-key-v1": k1}))
	if err != nil {
		t.Fatal(err)
	}
	if done, err := next.Reencrypt(ctx); err != nil || done != (datastore.Reencrypted{Moved: 1}) {
		t.Fatalf("re-encrypt %+v, %v", done, err)
	}
	retired, err := datastore.New(store, filament.SecretScope, "test-key-v2", k2)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := retired.Read(ctx, ref); err != nil || string(got.Value) != "rotated" {
		t.Fatalf("read with only the new key: %q, %v", got.Value, err)
	}

	if err := retired.Delete(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := retired.Read(ctx, ref); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("read after delete: %v", err)
	}
	if err := retired.RotateSecret(ctx, ref, original); !errors.Is(err, secret.ErrNotFound) {
		t.Fatal("rotation recreated a deleted secret")
	}
}
