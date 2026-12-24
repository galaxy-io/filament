package continuity

import (
	"testing"

	"github.com/galaxy-io/filament"
)

func TestContinuity(t *testing.T) {
	cfg := filament.ConfigSchema{Fields: []filament.ConfigField{{Name: "password", PreservesContinuity: true}, {Name: "parallelism", PreservesContinuity: true}}}
	src := filament.Ref{Connector: "postgres", Config: map[string]any{"database": "a"}, SecretRefs: map[string]string{"password": "old"}}
	dst := filament.Ref{Connector: "sink", Config: map[string]any{"parallelism": 2, "catalog": "A"}}
	fingerprint := func() string {
		fp, err := Fingerprint(Endpoint(src, cfg), Endpoint(dst, cfg), nil, "append")
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	before := fingerprint()
	if src.SecretRefs["password"] != "old" || dst.Config["parallelism"] != 2 {
		t.Fatal("mutated run configuration")
	}
	src.SecretRefs["password"] = "new"
	dst.Config["parallelism"] = 8
	if fingerprint() != before {
		t.Fatal("operational edit changed identity")
	}
	current := filament.ReplicationStream{ContinuityFingerprint: before}
	desired := current
	src.SecretRefs["dsn"] = "opaque"
	desired.ContinuityFingerprint = fingerprint()
	if review := Evaluate(current, desired); review == nil || review.Reason != "source configuration changed" {
		t.Fatal(review)
	}
	delete(src.SecretRefs, "dsn")
	dst.Config["catalog"] = "B"
	desired.ContinuityFingerprint = fingerprint()
	if review := Evaluate(current, desired); review == nil || review.Reason != "destination configuration changed" {
		t.Fatal(review)
	}
}

func TestNestedOperationalFields(t *testing.T) {
	auth := map[string]any{"user": "u", "password": "old"}
	ref := filament.Ref{Config: map[string]any{"auth": auth}, SecretRefs: map[string]string{"auth.password": "secret", "auth.other": "opaque"}}
	cfg := filament.ConfigSchema{Fields: []filament.ConfigField{{Name: "auth", Fields: []filament.ConfigField{{Name: "password", PreservesContinuity: true}}}}}
	got := Endpoint(ref, cfg)
	filtered := got.Config["auth"].(map[string]any)
	if len(filtered) != 1 || filtered["user"] != "u" || len(got.SecretRefs) != 1 || got.SecretRefs["auth.other"] != "opaque" || auth["password"] != "old" || len(ref.SecretRefs) != 2 {
		t.Fatal("incorrect nested projection")
	}
	ref.Config = nil
	if len(Endpoint(ref, cfg).SecretRefs) != 1 {
		t.Fatal("nested reference retained without inline config")
	}
}
