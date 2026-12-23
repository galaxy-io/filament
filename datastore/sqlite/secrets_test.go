package sqlite_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/galaxy-io/modules/secret"
	"github.com/galaxy-io/modules/secret/datastore"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
)

func TestSecretRotationUpdatesExistingTenantSecret(t *testing.T) {
	db := sqlite.NewMemory()
	defer func() { _ = db.Close() }()
	p, err := datastore.New(sqlite.NewSecretStore(db.DB()), filament.SecretScope, "test", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref := "shared-reference"
	value := secret.Secret{Tenant: string(filament.DefaultTenantID), Value: []byte("initial"), Meta: map[string]string{"field": "refresh_token"}}
	if err := p.Write(t.Context(), ref, value); err != nil {
		t.Fatal(err)
	}
	var before int64
	if err := db.DB().QueryRowContext(t.Context(), "SELECT created_at FROM secrets WHERE ref = ?", ref).Scan(&before); err != nil {
		t.Fatal(err)
	}
	value.Value = []byte("rotated-refresh")
	if err := p.RotateSecret(t.Context(), ref, value); err != nil {
		t.Fatal(err)
	}
	got, err := p.Read(t.Context(), ref)
	if err != nil || string(got.Value) != "rotated-refresh" || got.Meta["field"] != "refresh_token" {
		t.Fatal("rotation not persisted")
	}
	var count int
	var created int64
	var encrypted []byte
	if err := db.DB().QueryRowContext(t.Context(), "SELECT count(*), created_at, ciphertext FROM secrets WHERE ref = ?", ref).Scan(&count, &created, &encrypted); err != nil {
		t.Fatal(err)
	}
	if count != 1 || created != before || bytes.Contains(encrypted, value.Value) {
		t.Fatal("rotation replaced row or stored plaintext")
	}
	wrong := value
	wrong.Tenant = "other-tenant"
	if err := p.RotateSecret(t.Context(), ref, wrong); !errors.Is(err, secret.ErrNotFound) {
		t.Fatal("rotation crossed tenant boundary")
	}
	if err := p.Delete(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	if err := p.RotateSecret(t.Context(), ref, value); !errors.Is(err, secret.ErrNotFound) {
		t.Fatal("rotation recreated deleted secret")
	}
}

func TestSecretRefIsUniqueAcrossTenants(t *testing.T) {
	db := sqlite.NewMemory()
	defer func() { _ = db.Close() }()
	if err := db.EnsureTenant(t.Context(), "other", "Other"); err != nil {
		t.Fatal(err)
	}
	p, err := datastore.New(sqlite.NewSecretStore(db.DB()), filament.SecretScope, "test", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(t.Context(), "shared", secret.Secret{Tenant: string(filament.DefaultTenantID), Value: []byte("a")}); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(t.Context(), "shared", secret.Secret{Tenant: "other", Value: []byte("b")}); err == nil {
		t.Fatal("a second tenant wrote a ref another tenant holds")
	}
	if got, err := p.Read(t.Context(), "shared"); err != nil || string(got.Value) != "a" {
		t.Fatalf("read %q, %v", got.Value, err)
	}
}

func TestSecretsReencryptOntoNewKey(t *testing.T) {
	db := sqlite.NewMemory()
	defer func() { _ = db.Close() }()
	store := sqlite.NewSecretStore(db.DB())
	k1, k2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	old, err := datastore.New(store, filament.SecretScope, "default", k1)
	if err != nil {
		t.Fatal(err)
	}
	tenant := string(filament.DefaultTenantID)
	refs := []string{filament.SecretScope.Ref(tenant, "c1", "password", "v1"), filament.SecretScope.Ref(tenant, "c2", "token", "v1")}
	for _, ref := range refs {
		if err := old.Write(t.Context(), ref, secret.Secret{Tenant: tenant, Value: []byte(ref)}); err != nil {
			t.Fatal(err)
		}
	}
	next, err := datastore.New(store, filament.SecretScope, "k2", k2, datastore.WithDecryptKeys(map[string][]byte{"default": k1}))
	if err != nil {
		t.Fatal(err)
	}
	if done, err := next.Reencrypt(t.Context()); err != nil || done != (datastore.Reencrypted{Moved: 2}) {
		t.Fatalf("first pass %+v, %v", done, err)
	}
	if done, err := next.Reencrypt(t.Context()); err != nil || done != (datastore.Reencrypted{}) {
		t.Fatalf("second pass %+v, %v", done, err)
	}
	retired, err := datastore.New(store, filament.SecretScope, "k2", k2)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		if got, err := retired.Read(t.Context(), ref); err != nil || string(got.Value) != ref {
			t.Fatalf("read %s with only the new key: %q, %v", ref, got.Value, err)
		}
	}
}
