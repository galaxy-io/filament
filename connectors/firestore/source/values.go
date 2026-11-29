package firestore

import (
	"encoding/base64"
	"fmt"
	"math"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/genproto/googleapis/type/latlng"
)

// toJSONValue converts a value decoded by the Firestore SDK into one that
// encoding/json writes without loss or error.
//
//   - Timestamps become RFC 3339 strings in UTC with nanoseconds.
//   - Bytes become standard base64 strings.
//   - GeoPoints become {"latitude", "longitude"} objects.
//   - Document references become paths relative to the database root.
//   - NaN and infinities, which JSON cannot represent, become strings.
//   - Maps and arrays are converted recursively.
func toJSONValue(v any) any {
	switch x := v.(type) {
	case nil, bool, string, int64:
		return x
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
		return x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case *latlng.LatLng:
		if x == nil {
			return nil
		}
		return map[string]any{"latitude": x.GetLatitude(), "longitude": x.GetLongitude()}
	case *firestore.DocumentRef:
		if x == nil {
			return nil
		}
		return relativePath(x.Path)
	case firestore.Vector64:
		out := make([]any, len(x))
		for i, f := range x {
			out[i] = toJSONValue(f)
		}
		return out
	case firestore.Vector32:
		out := make([]any, len(x))
		for i, f := range x {
			out[i] = toJSONValue(float64(f))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = toJSONValue(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toJSONValue(e)
		}
		return out
	default:
		// The SDK documents the types above as the complete set. Keep an
		// unknown one visible rather than failing the run.
		return fmt.Sprint(x)
	}
}

// relativePath trims a full resource name such as
// "projects/p/databases/d/documents/users/u1" to "users/u1".
func relativePath(name string) string {
	const marker = "/documents/"
	if i := strings.Index(name, marker); i >= 0 {
		return name[i+len(marker):]
	}
	return name
}
