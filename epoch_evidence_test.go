package filament_test

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestMergeEvidenceAppliesReceiptsAndCopies(t *testing.T) {
	certified := map[string]filament.ReceiptEvidence{
		"orders":    {Format: "test", Version: 1, Payload: []byte("orders-1")},
		"customers": {Format: "test", Version: 1, Payload: []byte("customers-1")},
		"invoices":  {Format: "test", Version: 1, Payload: []byte("invoices-1")},
	}
	receipts := []filament.EpochReceipt{
		{Resource: "orders", Rows: 2, Evidence: &filament.ReceiptEvidence{Format: "test", Version: 1, Payload: []byte("orders-2")}},
		{Resource: "customers", Rows: 1},
		{Resource: "items", Rows: 3, Evidence: &filament.ReceiptEvidence{Format: "test", Version: 2, Payload: []byte("items-1")}},
	}
	merged := filament.MergeEvidence(certified, receipts)
	// customers was written without evidence, so its entry goes. invoices was
	// not written, so it keeps its entry.
	want := map[string]filament.ReceiptEvidence{
		"orders":   {Format: "test", Version: 1, Payload: []byte("orders-2")},
		"invoices": {Format: "test", Version: 1, Payload: []byte("invoices-1")},
		"items":    {Format: "test", Version: 2, Payload: []byte("items-1")},
	}
	if !reflect.DeepEqual(merged, want) {
		t.Fatalf("merged = %+v, want %+v", merged, want)
	}
	// The result owns its payloads, so neither input changes with it.
	merged["invoices"].Payload[0] = 'X'
	receipts[0].Evidence.Payload[0] = 'X'
	if string(certified["invoices"].Payload) != "invoices-1" || string(merged["orders"].Payload) != "orders-2" {
		t.Fatal("merged evidence shares payload bytes with its inputs")
	}
	if got := filament.MergeEvidence(nil, nil); got == nil || len(got) != 0 {
		t.Fatalf("empty merge = %#v, want an empty map", got)
	}
}

// A lost-response retry compares canonical bytes, so evidence must be part of
// them.
func TestCanonicalBytesIncludeReceiptEvidence(t *testing.T) {
	cert := filament.EpochCertificate{FormatVersion: filament.EpochCertificateFormatVersion, Tenant: "t", PipelineVersionID: "p", Ref: filament.EpochRef{Attempt: filament.AttemptRef{RunID: "r", ExecutionID: "e", StreamID: "s", Generation: 1, Token: 1}, Epoch: 1, MembershipRevision: 1}, Coverage: filament.Coverage{Positions: filament.DomainPositions{{Incarnation: "i", Domain: "log"}: {Codec: "c", Version: 1, Value: []byte("1")}}}, Receipts: []filament.EpochReceipt{{Resource: "events", Rows: 1, Evidence: &filament.ReceiptEvidence{Format: "test", Version: 1, Payload: []byte("a")}}}}
	before, err := cert.CanonicalBytes(testCodec{})
	if err != nil {
		t.Fatal(err)
	}
	changed := cert.Clone()
	changed.Receipts[0].Evidence.Payload = []byte("b")
	after, err := changed.CanonicalBytes(testCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, after) {
		t.Fatal("canonical bytes ignore receipt evidence")
	}
}
