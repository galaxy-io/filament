package filament

// LegacyCDC is transient admission evidence for an existing bounded route.
// An empty position means the route requires an explicit resync.
//
// Retire the legacy_cdc.go files, LegacyCDC fields, hooks and sqlc query
// once upgraded routes have committed an epoch. Other routes need a new baseline.
// Deprecated(legacy-cdc): Remove after checkpoint migration.
type LegacyCDC struct {
	StreamID, Fingerprint, Position string
}

// Matches limits a fingerprint upgrade to the exact generation reviewed by
// the legacy fingerprint check. Admission checks the checkpoint again under lock.
func (l *LegacyCDC) Matches(current ReplicationStream) bool {
	return l != nil && l.Position != "" && l.StreamID != "" && l.StreamID == current.ID && l.Fingerprint == current.ContinuityFingerprint
}
