package sink

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/rabbitmq/rabbitmq-stream-go-client/pkg/stream"
)

// producerName identifies one destination write of one resource on one stream.
// A second write, including an overlapping run, gets its own broker sequence
// and cannot acknowledge the first write's publishing ids as its own.
func producerName(tenant, pipeline, connection, streamName, resource, write, execution string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{tenant, pipeline, connection, streamName, resource, write, execution}, "\x00")))
	return "filament-" + hex.EncodeToString(sum[:8])
}

// watermarkFromQuery maps QueryPublisherSequence to the last stored publishing
// id. A missing sequence means the named producer has never published. A
// returned 0 is a real id, not an empty sequence. The protocol uses 0 for both
// only when the client collapses the missing-sequence error.
func watermarkFromQuery(last int64, err error) (int64, error) {
	if errors.Is(err, stream.OffsetNotFoundError) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	return last, nil
}

// assignPublishingIDs continues past the producer watermark. _filament_sequence
// is not used. A CDC source starts that counter over when it reopens, and
// RabbitMQ would then discard the new rows as duplicates.
func assignPublishingIDs(watermark int64, rows int) ([]int64, error) {
	if rows == 0 {
		return nil, nil
	}
	if watermark == math.MaxInt64 {
		return nil, fmt.Errorf("rabbitmq sink: publishing id space exhausted")
	}
	ids := make([]int64, rows)
	next := watermark
	for i := range ids {
		if next == math.MaxInt64 {
			return nil, fmt.Errorf("rabbitmq sink: publishing id space exhausted")
		}
		next++
		ids[i] = next
	}
	return ids, nil
}
