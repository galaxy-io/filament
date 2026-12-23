// Package continuity decides whether a route can keep its certified progress.
// Schema compatibility alone cannot identify a database or a change log.
package continuity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/galaxy-io/filament"
)

const prefix = "v2:"

// Endpoint keeps unknown settings and opaque secrets by default. A field
// must be explicitly classified by its connector to be safe to ignore.
func Endpoint(ref filament.Ref, config filament.ConfigSchema) filament.Ref {
	ref.Config = maps.Clone(ref.Config)
	ref.SecretRefs = maps.Clone(ref.SecretRefs)
	omitOperational(ref.Config, ref.SecretRefs, "", config.Fields)
	if len(ref.Config) == 0 {
		ref.Config = nil
	}
	if len(ref.SecretRefs) == 0 {
		ref.SecretRefs = nil
	}
	return ref
}

func omitOperational(cfg map[string]any, refs map[string]string, prefix string, fields []filament.ConfigField) {
	for _, field := range fields {
		path := prefix + field.Name
		if field.PreservesContinuity {
			delete(cfg, field.Name)
			delete(refs, path)
			continue
		}
		if len(field.Fields) == 0 {
			continue
		}
		child, ok := cfg[field.Name].(map[string]any)
		if ok {
			child = maps.Clone(child)
			cfg[field.Name] = child
		}
		omitOperational(child, refs, path+".", field.Fields)
	}
}

func digest(parts ...any) (string, error) {
	raw, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Fingerprint separates the three reasons a checkpoint may no longer apply.
// Only digests are persisted. Membership stays with the stream reconciler.
func Fingerprint(source, sink filament.Ref, planner map[string]any, write any) (string, error) {
	a, err := digest(source, planner)
	if err != nil {
		return "", err
	}
	b, err := digest(sink)
	if err != nil {
		return "", err
	}
	c, err := digest(write)
	if err != nil {
		return "", err
	}
	return prefix + a + ":" + b + ":" + c, nil
}

// Review requests consent to start over. There is no override to reuse a
// checkpoint from an incompatible generation.
type Review struct {
	Route, Reason, Token string
}

func (r *Review) Error() string {
	return fmt.Sprintf("stream %q needs review before starting a new generation (%s). Existing progress was preserved", r.Route, r.Reason)
}

// Evaluate is identical for read-only preview and locked admission. Old
// fingerprints can be upgraded in place only on an exact legacy match.
func Evaluate(current, desired filament.ReplicationStream) *Review {
	sameSource := current.SourceConnectionID == desired.SourceConnectionID
	sameSink := current.SinkConnectionID == desired.SinkConnectionID
	old, next := current.ContinuityFingerprint, desired.ContinuityFingerprint
	legacy := old != "" && !strings.HasPrefix(old, prefix) && strings.HasPrefix(next, prefix) && old == desired.LegacyFingerprint
	if sameSource && sameSink && (old == next || legacy || desired.LegacyCDC.Matches(current)) {
		return nil
	}
	var reasons []string
	a, b := strings.Split(old, ":"), strings.Split(next, ":")
	sameFormat := strings.HasPrefix(old, prefix) && strings.HasPrefix(next, prefix) && len(a) == 4 && len(b) == 4
	if !sameSource || sameFormat && a[1] != b[1] {
		reasons = append(reasons, "source configuration changed")
	}
	if !sameSink || sameFormat && a[2] != b[2] {
		reasons = append(reasons, "destination configuration changed")
	}
	if sameFormat && a[3] != b[3] {
		reasons = append(reasons, "write mode or delivery changed")
	}
	if !sameFormat {
		reasons = append(reasons, "previous stream settings could not be verified")
	}
	token, _ := digest(current.Tenant, current.PipelineID, current.Route, current.ID, current.Generation, old, desired.CreatedFromPipelineVersionID, desired.SourceConnectionID, desired.SinkConnectionID, next)
	return &Review{Route: desired.Route, Reason: strings.Join(reasons, ", "), Token: token}
}
