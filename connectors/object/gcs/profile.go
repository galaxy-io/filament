package gcs

import (
	"github.com/galaxy-io/filament/conform"
	object "github.com/galaxy-io/filament/connectors/object/internal"
)

// TypeProfile is what the configured file format holds. It replaces the
// spec's profile, which answers for the default format.
func (s *Sink) TypeProfile() conform.Profile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return object.TypeProfile(s.format)
}
