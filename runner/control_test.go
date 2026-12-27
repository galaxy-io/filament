package runner

import "testing"

// newTestControl builds a runControl without subscriptions and counts how
// often it cancels extraction.
func newTestControl() (*runControl, *int) {
	cancels := 0
	return &runControl{cancelDrain: func() {}, cancelExtract: func() { cancels++ }}, &cancels
}

// The tracker can publish the same pause or cancel request twice, when a
// failed save redelivers run.started. A repeated request must change nothing.
func TestRepeatedControlRequestIsNoOp(t *testing.T) {
	t.Run("pause", func(t *testing.T) {
		c, _ := newTestControl()
		if !c.request(controlPause) {
			t.Fatal("first pause reported no change")
		}
		if c.request(controlPause) {
			t.Fatal("repeated pause reported a change")
		}
		if got := c.requested(); got != controlPause {
			t.Fatalf("requested = %s, want pause", got)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		c, _ := newTestControl()
		if !c.request(controlCancel) {
			t.Fatal("first cancel reported no change")
		}
		if c.request(controlCancel) {
			t.Fatal("repeated cancel reported a change")
		}
		if got := c.requested(); got != controlCancel {
			t.Fatalf("requested = %s, want cancel", got)
		}
	})
	t.Run("cancel overrides pause", func(t *testing.T) {
		c, _ := newTestControl()
		c.request(controlPause)
		if !c.request(controlCancel) {
			t.Fatal("cancel after pause reported no change")
		}
		if got := c.requested(); got != controlCancel {
			t.Fatalf("requested = %s, want cancel", got)
		}
	})
	t.Run("pause after cancel", func(t *testing.T) {
		c, _ := newTestControl()
		c.request(controlCancel)
		if c.request(controlPause) {
			t.Fatal("pause after cancel reported a change")
		}
		if got := c.requested(); got != controlCancel {
			t.Fatalf("requested = %s, want cancel kept", got)
		}
	})
}

// Once the worker has sealed its outcome, a late request is ignored.
func TestSealedControlIgnoresRequests(t *testing.T) {
	c, cancels := newTestControl()
	c.request(controlPause)
	before := *cancels
	if got := c.seal(); got != controlPause {
		t.Fatalf("seal = %s, want pause", got)
	}
	for _, signal := range []controlSignal{controlPause, controlCancel} {
		if c.request(signal) {
			t.Fatalf("%s after seal reported a change", signal)
		}
	}
	if got := c.requested(); got != controlPause {
		t.Fatalf("requested = %s after seal, want pause", got)
	}
	if *cancels != before {
		t.Fatalf("extraction canceled %d more times after seal", *cancels-before)
	}
}
