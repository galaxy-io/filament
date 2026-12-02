package webhooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

// The vector was computed independently with Node's crypto module, following
// Framer's documented verification:
//
//	"sha256=" + createHmac("sha256", secret).update(rawBody).update(submissionId).digest("hex")
const (
	framerVectorSecret     = "fmr-test-vector-secret-0123456789abcdef"
	framerVectorBody       = `{"name":"Ada Lovelace","email":"ada@example.com","message":"Hello from Framer"}`
	framerVectorSubmission = "5f0c2a4e-8b1d-4c3e-9a7f-2d6b1e0c9f13"
	framerVectorSignature  = "sha256=8b1f51a6669e60ae04de66803576a6130f77b61f0ab150e22121d3f338ce2de2"
)

func framerSignature(key []byte, body, submission string) string {
	return "sha256=" + hex.EncodeToString(sign(sha256.New, key, []byte(body+submission)))
}

func framerHeader(signature, submission string) http.Header {
	header := http.Header{}
	header.Set("Framer-Signature", signature)
	header.Set("Framer-Webhook-Submission-Id", submission)
	return header
}

func mustFramer(t *testing.T) Verifier {
	t.Helper()
	v, err := BuildVerifier(Framer, nil)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestFramerTestVector(t *testing.T) {
	if got := framerSignature([]byte(framerVectorSecret), framerVectorBody, framerVectorSubmission); got != framerVectorSignature {
		t.Fatalf("signature = %s, want %s", got, framerVectorSignature)
	}
	header := framerHeader(framerVectorSignature, framerVectorSubmission)
	id, err := mustFramer(t).Verify(header, []byte(framerVectorBody), [][]byte{[]byte(framerVectorSecret)}, time.Unix(0, 0))
	if err != nil || id != framerVectorSubmission {
		t.Fatalf("Verify = %q, %v", id, err)
	}
}

func TestFramerRejects(t *testing.T) {
	v := mustFramer(t)
	keys := [][]byte{[]byte(framerVectorSecret)}
	body := []byte(framerVectorBody)
	for name, tc := range map[string]struct {
		header http.Header
		body   []byte
	}{
		"wrong secret": {
			header: framerHeader(framerSignature([]byte("another-secret-of-at-least-32-chars!"), framerVectorBody, framerVectorSubmission), framerVectorSubmission),
			body:   body,
		},
		"tampered body": {
			header: framerHeader(framerVectorSignature, framerVectorSubmission),
			body:   []byte(strings.Replace(framerVectorBody, "Ada", "Eve", 1)),
		},
		"re-serialized body": {
			header: framerHeader(framerVectorSignature, framerVectorSubmission),
			body:   []byte(strings.ReplaceAll(framerVectorBody, ",", ", ")),
		},
		"other submission ID": {
			header: framerHeader(framerVectorSignature, "another-submission"),
			body:   body,
		},
		"missing submission ID": {header: http.Header{"Framer-Signature": {framerVectorSignature}}, body: body},
		"unsigned":              {header: http.Header{"Framer-Webhook-Submission-Id": {framerVectorSubmission}}, body: body},
		"repeated signature": {
			header: http.Header{
				"Framer-Signature":             {framerVectorSignature, framerVectorSignature},
				"Framer-Webhook-Submission-Id": {framerVectorSubmission},
			},
			body: body,
		},
	} {
		if _, err := v.Verify(tc.header, tc.body, keys, time.Unix(0, 0)); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: err = %v, want ErrUnauthorized", name, err)
		}
	}
}

// Each endpoint accepts only its own scheme. A Framer request does not verify
// on a generic webhook endpoint, and a Filament request does not verify on a
// Framer endpoint, even under the same key.
func TestVerifiersAcceptOnlyTheirOwnScheme(t *testing.T) {
	generic, _ := BuildVerifier(GenericHMAC, nil)
	key := []byte(framerVectorSecret)
	now := time.Unix(1_700_000_000, 0)
	ts := strconv.FormatInt(now.Unix(), 10)
	body := []byte(framerVectorBody)

	framerRequest := framerHeader(framerVectorSignature, framerVectorSubmission)
	if _, err := generic.Verify(framerRequest, body, [][]byte{key}, now); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("generic endpoint, Framer request: err = %v, want ErrUnauthorized", err)
	}
	filamentRequest := http.Header{}
	filamentRequest.Set("X-Filament-Delivery-Id", "d1")
	filamentRequest.Set("X-Filament-Timestamp", ts)
	filamentRequest.Set("X-Filament-Signature", "sha256="+hex.EncodeToString(sign(sha256.New, key, []byte(ts+".d1."+string(body)))))
	if _, err := mustFramer(t).Verify(filamentRequest, body, [][]byte{key}, now); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Framer endpoint, Filament request: err = %v, want ErrUnauthorized", err)
	}
}

// Framer refuses secrets under 32 characters, so the source mints longer keys
// and rejects shorter imported ones.
func TestFramerKeyFormat(t *testing.T) {
	format, ok := mustFramer(t).(KeyFormat)
	if !ok {
		t.Fatal("the Framer verifier has no key format")
	}
	minted, err := format.MintKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(minted) < 32 || format.ValidateKey(minted) != nil {
		t.Fatalf("minted key of %d characters does not validate", len(minted))
	}
	header := framerHeader(framerSignature([]byte(minted), framerVectorBody, framerVectorSubmission), framerVectorSubmission)
	if _, err := mustFramer(t).Verify(header, []byte(framerVectorBody), [][]byte{[]byte(minted)}, time.Unix(0, 0)); err != nil {
		t.Fatalf("minted key does not verify: %v", err)
	}
	if err := format.ValidateKey(strings.Repeat("k", 31)); err == nil {
		t.Fatal("a 31 character key was accepted")
	}
	if err := format.ValidateKey(strings.Repeat("k", 32)); err != nil {
		t.Fatalf("a 32 character key was rejected: %v", err)
	}
}

func TestReceiverStoresFramerDelivery(t *testing.T) {
	box := &stubInbox{}
	h := &Receiver{
		Endpoints: stubResolver{Resolved{
			Endpoint: Endpoint{
				Tenant: filament.DefaultTenantID, SourceID: receiverSource, Verifier: Framer,
				Enabled: true, Accepting: true, Resources: []string{"contact_form"}, SuccessStatus: http.StatusAccepted,
			},
			Keys: [][]byte{[]byte(framerVectorSecret)},
		}},
		Inbox: box,
	}
	r := httptest.NewRequest(http.MethodPost, Path+receiverSource+"/contact_form", strings.NewReader(framerVectorBody))
	r.Header = framerHeader(framerVectorSignature, framerVectorSubmission)
	if w := serve(h, r); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	if len(box.accepted) != 1 {
		t.Fatalf("accepted %d deliveries, want 1", len(box.accepted))
	}
	got := box.accepted[0]
	if got.ProviderDeliveryID != framerVectorSubmission || got.Resource != "contact_form" || string(got.Body) != framerVectorBody {
		t.Fatalf("accepted %+v", got)
	}
}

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

// A rotated key keeps verifying Framer deliveries for PreviousKeyGrace.
func TestFramerPreviousKeyWindow(t *testing.T) {
	rotatedAt := time.Unix(1_700_000_000, 0)
	current, previous := []byte("current-key-0123456789abcdef-0123456"), []byte(framerVectorSecret)
	endpoint := Endpoint{
		Tenant: filament.DefaultTenantID, SourceID: receiverSource, Verifier: Framer,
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
		header := framerHeader(framerSignature(key, framerVectorBody, framerVectorSubmission), framerVectorSubmission)
		_, err = resolved.Verifier.Verify(header, []byte(framerVectorBody), resolved.Keys, at)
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
