package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/modules/secret"
	"github.com/galaxy-io/modules/secret/datastore"

	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
)

// SecretStore is the secrets table as the datastore secret provider uses it.
// A ref is unique across tenants, so a ref with no tenant is matched on ref
// alone.
type SecretStore struct {
	q *sqlcgen.Queries
}

var (
	_ datastore.Store       = (*SecretStore)(nil)
	_ datastore.Reencrypter = (*SecretStore)(nil)
)

// NewSecretStore returns the secrets table in pool for the datastore secret
// provider.
func NewSecretStore(pool *pgxpool.Pool) *SecretStore { return &SecretStore{q: sqlcgen.New(pool)} }

// Put inserts the row or replaces the one at its tenant and ref.
func (st *SecretStore) Put(ctx context.Context, r datastore.Row) error {
	return st.q.WriteSecret(ctx, sqlcgen.WriteSecretParams{
		TenantID: r.Tenant, Ref: r.Ref, Ciphertext: r.Ciphertext, Nonce: r.Nonce, KeyID: r.KeyID, Metadata: r.Meta,
	})
}

// Replace updates the row at its tenant and ref, reporting false when there
// is none.
func (st *SecretStore) Replace(ctx context.Context, r datastore.Row) (bool, error) {
	n, err := st.q.RotateSecret(ctx, sqlcgen.RotateSecretParams{
		TenantID: r.Tenant, Ref: r.Ref, Ciphertext: r.Ciphertext, Nonce: r.Nonce, KeyID: r.KeyID, Metadata: r.Meta,
	})
	return n > 0, err
}

// Get returns the row at ref, wrapping secret.ErrNotFound when there is none
// or it belongs to a tenant other than tenant.
func (st *SecretStore) Get(ctx context.Context, tenant, ref string) (datastore.Row, error) {
	row, err := st.q.ReadSecret(ctx, ref)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tenant != "" && row.TenantID != tenant {
		return datastore.Row{}, fmt.Errorf("%w: %s", secret.ErrNotFound, ref)
	}
	if err != nil {
		return datastore.Row{}, err
	}
	return datastore.Row{
		Tenant: row.TenantID, Ref: row.Ref, Ciphertext: row.Ciphertext, Nonce: row.Nonce, KeyID: row.KeyID, Meta: row.Metadata,
	}, nil
}

// Delete removes the row at ref, and only tenant's when tenant is set; a
// missing row is not an error.
func (st *SecretStore) Delete(ctx context.Context, tenant, ref string) error {
	if tenant == "" {
		return st.q.DeleteSecret(ctx, ref)
	}
	return st.q.DeleteTenantSecret(ctx, sqlcgen.DeleteTenantSecretParams{TenantID: tenant, Ref: ref})
}

// Rows returns up to limit rows of every tenant, ordered by ref, after the
// ref after, for re-encrypting them under the current key.
func (st *SecretStore) Rows(ctx context.Context, after string, limit int) ([]datastore.Row, error) {
	rows, err := st.q.ListSecretsAfter(ctx, sqlcgen.ListSecretsAfterParams{Ref: after, RowLimit: int32(min(limit, math.MaxInt32))}) //nolint:gosec // bounded above
	if err != nil {
		return nil, err
	}
	out := make([]datastore.Row, len(rows))
	for i, row := range rows {
		out[i] = datastore.Row{
			Tenant: row.TenantID, Ref: row.Ref, Ciphertext: row.Ciphertext, Nonce: row.Nonce, KeyID: row.KeyID, Meta: row.Metadata,
		}
	}
	return out, nil
}

// Swap re-encrypts the row at its tenant and ref only while its ciphertext is
// still old, reporting whether it did, so a write since it was read is kept.
func (st *SecretStore) Swap(ctx context.Context, r datastore.Row, old []byte) (bool, error) {
	n, err := st.q.SwapSecret(ctx, sqlcgen.SwapSecretParams{
		TenantID: r.Tenant, Ref: r.Ref, Ciphertext: r.Ciphertext, Nonce: r.Nonce, KeyID: r.KeyID, OldCiphertext: old,
	})
	return n > 0, err
}
