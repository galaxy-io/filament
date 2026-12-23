package streamkit

import "github.com/galaxy-io/filament"

// ResumePositions binds a legacy cursor to the live log for normal codec and
// retention checks. The first cut must certify it even on an idle source.
// After migration, use opts.CommittedPositions directly.
// Deprecated(legacy-cdc): Remove after checkpoint migration.
func ResumePositions(opts filament.StreamOpenOpts, domain filament.DomainKey, codec string) filament.DomainPositions {
	if len(opts.CommittedPositions) > 0 || opts.LegacyCDCPosition == "" {
		return opts.CommittedPositions
	}
	return filament.DomainPositions{domain: {Codec: codec, Value: []byte(opts.LegacyCDCPosition)}}
}
