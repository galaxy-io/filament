// Package secret selects the secret.Secrets provider.
package secret

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/modules/secret"
	"github.com/galaxy-io/modules/secret/aws"
	"github.com/galaxy-io/modules/secret/datastore"
	"github.com/galaxy-io/modules/secret/gcp"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/datastore/sqlite"
)

// FromEnv selects the provider per SECRET_PROVIDER. Unset, secrets live in
// the datastore, encrypted with ENCRYPTION_KEY, or with the keys in
// ENCRYPTION_KEYS_DIR, one per file, under the key id ENCRYPTION_KEY_ID: the
// provider is chosen by the store's native handle, so it follows
// PERSISTENCE_PROVIDER. External providers use their SDK's default credential
// chain and root secret names at SECRETS_PREFIX when set.
func FromEnv(ctx context.Context, store filament.DataStore) (secret.Secrets, error) {
	switch provider := os.Getenv("SECRET_PROVIDER"); provider {
	case "":
		return fromStore(store)
	case "aws-secrets-manager":
		var opts []aws.Option
		if prefix := os.Getenv("SECRETS_PREFIX"); prefix != "" {
			opts = append(opts, aws.WithPrefix(prefix))
		}
		return aws.NewFromConfig(ctx, filament.SecretScope, opts...)
	case "gcp-secret-manager":
		var opts []gcp.Option
		if prefix := os.Getenv("SECRETS_PREFIX"); prefix != "" {
			opts = append(opts, gcp.WithPrefix(prefix))
		}
		return gcp.NewFromConfig(ctx, filament.SecretScope, os.Getenv("GCP_PROJECT_ID"), os.Getenv("GCP_REGION"), opts...)
	default:
		return nil, fmt.Errorf("secret: unknown SECRET_PROVIDER %q (unset for the datastore, aws-secrets-manager, gcp-secret-manager)", provider)
	}
}

func fromStore(store filament.DataStore) (*datastore.Provider, error) {
	switch s := store.(type) {
	case interface{ Pool() *pgxpool.Pool }:
		return datastore.NewFromEnv(postgres.NewSecretStore(s.Pool()), filament.SecretScope, datastore.WithName("postgres"))
	case interface{ DB() *sql.DB }:
		return datastore.NewFromEnv(sqlite.NewSecretStore(s.DB()), filament.SecretScope, datastore.WithName("sqlite"))
	}
	return nil, fmt.Errorf("secret: datastore %q has no secrets provider", store.Name())
}

// KeyID is the id of the key datastore secrets are encrypted with, from
// ENCRYPTION_KEY_ID, or empty for an external SECRET_PROVIDER.
func KeyID() string {
	if os.Getenv("SECRET_PROVIDER") != "" {
		return ""
	}
	return cmp.Or(os.Getenv("ENCRYPTION_KEY_ID"), "default")
}

// keepInterval is how often a server re-encrypts during a key rotation.
const keepInterval = 10 * time.Minute

// KeepCurrent moves datastore secrets onto ENCRYPTION_KEY_ID in the
// background while a key rotation is in progress, until ctx ends. It does
// nothing for external providers or when only one key is configured.
func KeepCurrent(ctx context.Context, secrets secret.Secrets) {
	var p *datastore.Provider
	switch s := secrets.(type) {
	case *datastore.Provider:
		p = s
	case localSecrets:
		p = s.stored
	}
	if p != nil {
		go p.KeepCurrent(ctx, keepInterval, nil)
	}
}
