package object

import (
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/encoder"
	jsonencoder "github.com/galaxy-io/filament/connectors/internal/json"
	parquetencoder "github.com/galaxy-io/filament/connectors/internal/parquet"
)

// TypeProfile is what an object sink's files hold in the format it writes.
// Parquet stores every value as the engine carries it. The JSON formats need
// a number, a string and a JSON column they can spell, so theirs is the
// narrower profile. It also answers for a sink that is not configured yet.
func TypeProfile(format encoder.FileFormat) conform.Profile {
	if format == encoder.FileFormatParquet {
		return parquetencoder.TypeProfile()
	}
	return jsonencoder.TypeProfile()
}
