package inbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// purgedStream is a stream whose newest message was purged.
type purgedStream struct{ testStream }

func (*purgedStream) GetMsg(context.Context, uint64, ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error) {
	return nil, jetstream.ErrMsgNotFound
}

type pendingConsumer struct {
	timeoutConsumer
	pending uint64
}

func (c *pendingConsumer) CachedInfo() *jetstream.ConsumerInfo {
	return &jetstream.ConsumerInfo{NumPending: c.pending}
}

func TestFirstAfterWithNewestMessagePurged(t *testing.T) {
	first := func(pending uint64) (uint64, error) {
		i := &Inbox{stream: &purgedStream{testStream{next: &pendingConsumer{pending: pending}}}}
		return i.firstAfter(context.Background(), time.Now().Add(-time.Hour), 10)
	}
	if seq, err := first(0); err != nil || seq != 11 {
		t.Errorf("none after the cutoff: sequence = %d, error = %v, want 11", seq, err)
	}
	// The server has newer messages but did not send one in time.
	if _, err := first(3); !errors.Is(err, nats.ErrTimeout) {
		t.Errorf("slow server: error = %v, want a timeout", err)
	}
}
