-- name: WriteSecret :exec
INSERT INTO secrets (tenant_id, ref, ciphertext, nonce, key_id, metadata, updated_at)
VALUES (@tenant_id, @ref, @ciphertext, @nonce, @key_id, @metadata, now())
ON CONFLICT (tenant_id, ref) DO UPDATE SET
    ciphertext = EXCLUDED.ciphertext,
    nonce = EXCLUDED.nonce,
    key_id = EXCLUDED.key_id,
    metadata = EXCLUDED.metadata,
    updated_at = now();

-- name: ReadSecret :one
SELECT tenant_id, ref, ciphertext, nonce, key_id, metadata FROM secrets WHERE ref = @ref;

-- name: DeleteSecret :exec
DELETE FROM secrets WHERE ref = @ref;

-- name: DeleteTenantSecret :exec
DELETE FROM secrets WHERE tenant_id = @tenant_id AND ref = @ref;

-- name: RotateSecret :execrows
UPDATE secrets SET ciphertext = @ciphertext, nonce = @nonce, key_id = @key_id,
    metadata = @metadata, updated_at = now()
WHERE tenant_id = @tenant_id AND ref = @ref;

-- name: ListSecretsAfter :many
SELECT tenant_id, ref, ciphertext, nonce, key_id, metadata FROM secrets
WHERE ref > @ref ORDER BY ref LIMIT @row_limit;

-- name: SwapSecret :execrows
UPDATE secrets SET ciphertext = @ciphertext, nonce = @nonce, key_id = @key_id, updated_at = now()
WHERE tenant_id = @tenant_id AND ref = @ref AND ciphertext = @old_ciphertext;
