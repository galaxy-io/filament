package sink

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/sqs/internal/client"
)

func TestValidateConnectionConfig(t *testing.T) {
	s := New()

	tests := []struct {
		name    string
		cfg     map[string]any
		wantErr bool
	}{
		{
			name: "valid instance_profile",
			cfg: map[string]any{
				"region":      "us-east-1",
				"auth_method": client.AuthMethodInstanceProfile,
			},
		},
		{
			name: "valid iam_credentials with custom endpoint",
			cfg: map[string]any{
				"region":            "us-east-1",
				"endpoint":          "http://localhost:4566",
				"auth_method":       client.AuthMethodIAMCredentials,
				"access_key_id":     "test",
				"secret_access_key": "test",
			},
		},
		{
			name:    "missing region",
			cfg:     map[string]any{"auth_method": client.AuthMethodInstanceProfile},
			wantErr: true,
		},
		{
			name: "iam_credentials missing secret",
			cfg: map[string]any{
				"region":        "us-east-1",
				"auth_method":   client.AuthMethodIAMCredentials,
				"access_key_id": "test",
			},
			wantErr: true,
		},
		{
			name: "instance_profile rejects iam credentials",
			cfg: map[string]any{
				"region":        "us-east-1",
				"auth_method":   client.AuthMethodInstanceProfile,
				"access_key_id": "test",
			},
			wantErr: true,
		},
		{
			name: "unsupported auth_method",
			cfg: map[string]any{
				"region":      "us-east-1",
				"auth_method": "oauth2",
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Validate(filament.NewConfig(tc.cfg))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestResolvePipelineConfig(t *testing.T) {
	c, err := resolve(filament.NewConfig(map[string]any{
		"queue_url":        "https://sqs.us-east-1.amazonaws.com/123456789012/events.fifo",
		"message_group_id": "{tenant}-{resource}",
		"max_retries":      3,
		"publish_timeout":  "15s",
	}), "acme")
	if err != nil {
		t.Fatalf("resolve() unexpected error: %v", err)
	}
	if !c.isFIFO {
		t.Error("expected isFIFO = true for .fifo queue URL")
	}
	if got := c.expandGroupID("orders"); got != "acme-orders" {
		t.Errorf("expandGroupID() = %q, want %q", got, "acme-orders")
	}
	if c.maxRetries != 3 {
		t.Errorf("maxRetries = %d, want 3", c.maxRetries)
	}

	cZero, err := resolve(filament.NewConfig(map[string]any{
		"queue_url":   "https://sqs.us-east-1.amazonaws.com/123456789012/events",
		"max_retries": 0,
	}), "acme")
	if err != nil {
		t.Fatalf("resolve() with max_retries=0 unexpected error: %v", err)
	}
	if cZero.maxRetries != 0 {
		t.Errorf("maxRetries = %d, want explicit 0", cZero.maxRetries)
	}

	if _, err := resolve(filament.NewConfig(map[string]any{"queue_url": "not-a-url"}), "acme"); err == nil {
		t.Error("expected error for invalid queue_url")
	}
	for _, badRetries := range []any{-1, 21, "99", "abc"} {
		if _, err := resolve(filament.NewConfig(map[string]any{
			"queue_url":   "https://sqs.us-east-1.amazonaws.com/123/q",
			"max_retries": badRetries,
		}), "acme"); err == nil {
			t.Errorf("expected error for invalid max_retries=%v", badRetries)
		}
	}

	// Spaces in resource names produce an SQS-safe 64-char hex token.
	spaced := config{messageGroupID: "{resource}"}.expandGroupID("order items")
	if !isValidSQSGroupID(spaced) || len(spaced) != 64 {
		t.Errorf("expandGroupID(\"order items\") = %q, want 64-char SQS-safe hash", spaced)
	}

	// Over-length (>128 bytes) group IDs with shared prefix hash distinctly instead of truncating.
	prefix := strings.Repeat("a", 128)
	g1 := config{messageGroupID: "{resource}"}.expandGroupID(prefix + "-one")
	g2 := config{messageGroupID: "{resource}"}.expandGroupID(prefix + "-two")
	if !isValidSQSGroupID(g1) || !isValidSQSGroupID(g2) || g1 == g2 {
		t.Errorf("expected distinct valid hashes for over-length group IDs, got %q and %q", g1, g2)
	}
}
