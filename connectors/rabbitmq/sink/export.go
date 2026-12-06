//go:build integration

package sink

// SetConfirmFaultForTest installs a one-shot fault applied after the broker
// confirms every message in the next batch. Pass nil to clear it.
//
// The integration replay test lives in another module, so this cannot sit in
// export_test.go. The integration build tag keeps it out of the server binary.
func SetConfirmFaultForTest(fn func() error) {
	if fn == nil {
		confirmFaultForTest.Store(nil)
		return
	}
	confirmFaultForTest.Store(&fn)
}
