package filament

import "github.com/galaxy-io/filament/conform"

// TypeProfiler lets a source or sink replace its declared profile when
// bounds depend on configuration or the connected server version.
type TypeProfiler interface {
	TypeProfile() conform.Profile
}

// TypeProfileOf resolves the profile after a connector is configured or
// opened. A dynamic profile replaces the entire declaration, even if empty.
func TypeProfileOf(connector any, declared conform.Profile) conform.Profile {
	if profiler, ok := connector.(TypeProfiler); ok {
		return profiler.TypeProfile()
	}
	return declared
}
