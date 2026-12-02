package webhooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

type keyLoader struct{ endpoint Endpoint }

func (l keyLoader) LoadWebhookEndpoint(context.Context, string) (Endpoint, error) {
	return l.endpoint, nil
}

type keySecrets map[string][]byte

func (s keySecrets) Read(_ context.Context, ref string) (filament.Secret, error) {
	return filament.Secret{Value: s[ref]}, nil
}
func (keySecrets) Write(context.Context, string, filament.Secret) error { return nil }
func (keySecrets) Delete(context.Context, string) error                 { return nil }
func (keySecrets) Name() string                                         { return "test" }

// A rotated key keeps verifying for PreviousKeyGrace. A sender with no
// timestamp, which has no freshness check, loses the old key on time too.
func TestPreviousKeyVerifiesUntilGraceEnds(t *testing.T) {
	rotatedAt := time.Unix(1_700_000_000, 0)
	current, previous := []byte("current-key-0123456789abcdef-0123456"), []byte(framerSecret)
	endpoint := Endpoint{
		Tenant: filament.DefaultTenantID, SourceID: receiverSource,
		Verifier: HMAC, VerifierParams: json.RawMessage(bodyThenID),
		SecretRefs:           []string{"current", "previous"},
		PreviousKeyExpiresAt: rotatedAt.Add(PreviousKeyGrace),
	}
	secrets := keySecrets{"current": current, "previous": previous}
	verify := func(at time.Time, key []byte) error {
		cache := &EndpointCache{Loader: keyLoader{endpoint}, Secrets: secrets, Now: func() time.Time { return at }}
		resolved, err := cache.Resolve(context.Background(), receiverSource)
		if err != nil {
			t.Fatal(err)
		}
		signature := "sha256=" + hex.EncodeToString(sign(sha256.New, key, []byte(framerBody+framerSubmission)))
		_, err = resolved.Verifier.Verify(bodyThenIDHeader(signature, framerSubmission), []byte(framerBody), resolved.Keys, at)
		return err
	}
	inside := rotatedAt.Add(PreviousKeyGrace - time.Second)
	if err := verify(inside, previous); err != nil {
		t.Fatalf("previous key inside the window: %v", err)
	}
	expired := rotatedAt.Add(PreviousKeyGrace)
	if err := verify(expired, previous); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("previous key after the window: err = %v, want ErrUnauthorized", err)
	}
	if err := verify(expired, current); err != nil {
		t.Fatalf("current key after the window: %v", err)
	}
}
