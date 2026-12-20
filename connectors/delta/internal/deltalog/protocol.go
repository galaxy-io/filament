package deltalog

import (
	"fmt"
	"strings"
)

// The protocol this package writes, and the newest it writes to: no table
// features, column mapping, deletion vectors, or check constraints.
const (
	ReaderVersion = 1
	WriterVersion = 2
)

// NewProtocol is the protocol of a table this package creates.
func NewProtocol() Protocol {
	return Protocol{MinReaderVersion: ReaderVersion, MinWriterVersion: WriterVersion}
}

// appendOnlyKey is the table property that forbids removing data files.
const appendOnlyKey = "delta.appendOnly"

// CheckWritable fails with ErrUnsupported when writing the table would need
// a feature this package does not implement. replace is a write that removes
// data files.
func (s *Snapshot) CheckWritable(replace bool) error {
	p := s.Protocol
	if p.MinReaderVersion > ReaderVersion || p.MinWriterVersion > WriterVersion {
		features := ""
		if all := append(append([]string{}, p.ReaderFeatures...), p.WriterFeatures...); len(all) > 0 {
			features = " (" + strings.Join(all, ", ") + ")"
		}
		return fmt.Errorf("%w: the table needs reader version %d and writer version %d%s, and this sink writes tables up to reader version %d and writer version %d", ErrUnsupported, p.MinReaderVersion, p.MinWriterVersion, features, ReaderVersion, WriterVersion)
	}
	if provider := s.Metadata.Format.Provider; provider != "" && !strings.EqualFold(provider, "parquet") {
		return fmt.Errorf("%w: data files are %s, not parquet", ErrUnsupported, provider)
	}
	if cols := s.Metadata.PartitionColumns; len(cols) > 0 {
		return fmt.Errorf("%w: the table is partitioned by %s, and this sink does not write partitioned tables yet", ErrUnsupported, strings.Join(cols, ", "))
	}
	if s.Schema.hasInvariants() {
		return fmt.Errorf("%w: the table has column invariants, which this sink does not check", ErrUnsupported)
	}
	if replace && strings.EqualFold(s.Metadata.Configuration[appendOnlyKey], "true") {
		return fmt.Errorf("%w: the table sets %s, so a replace cannot remove its rows", ErrUnsupported, appendOnlyKey)
	}
	return nil
}
