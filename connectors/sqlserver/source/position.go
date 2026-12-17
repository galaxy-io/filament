package sqlserver

import (
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

const (
	// PositionCodec identifies a continuous stream's position: the commit LSN
	// of the last transaction it has read, as 20 hex digits.
	PositionCodec = "sqlserver.cdc.lsn"
	// BaselineCodec identifies a table's baseline cursor.
	BaselineCodec = "sqlserver.baseline.cursor"
)

// LSNCodec orders commit LSNs.
type LSNCodec struct{}

// Validate checks the codec version and the LSN.
func (LSNCodec) Validate(p filament.Position) error {
	if p.Codec != PositionCodec || p.Version != 0 {
		return fmt.Errorf("sqlserver: unsupported position codec")
	}
	if err := p.Validate(); err != nil {
		return err
	}
	_, err := parseLSN(string(p.Value))
	return err
}

// Canonicalize returns the LSN as 20 lower-case hex digits.
func (c LSNCodec) Canonicalize(p filament.Position) (filament.Position, error) {
	if err := c.Validate(p); err != nil {
		return filament.Position{}, err
	}
	l, _ := parseLSN(string(p.Value))
	return lsnPosition(l), nil
}

// Compare orders LSNs bytewise, which is their numeric order.
func (c LSNCodec) Compare(a, b filament.Position) (filament.PositionOrder, error) {
	if a.Codec != b.Codec || a.Version != b.Version {
		return filament.PositionIncomparable, nil
	}
	if err := c.Validate(a); err != nil {
		return filament.PositionIncomparable, err
	}
	if err := c.Validate(b); err != nil {
		return filament.PositionIncomparable, err
	}
	x, _ := parseLSN(string(a.Value))
	y, _ := parseLSN(string(b.Value))
	switch x.compare(y) {
	case -1:
		return filament.PositionBefore, nil
	case 1:
		return filament.PositionAfter, nil
	}
	return filament.PositionEqual, nil
}

// Lookup resolves the source's position codecs without a connection.
func (*Source) Lookup(name string, version int) (filament.PositionCodec, error) {
	switch {
	case name == PositionCodec && version == 0:
		return LSNCodec{}, nil
	case name == BaselineCodec && version == 0:
		return streamkit.BaselineCursorCodec{Name: BaselineCodec}, nil
	}
	return nil, fmt.Errorf("%w: %s v%d", streamkit.ErrUnknownCodec, name, version)
}

func lsnPosition(l lsn) filament.Position {
	return filament.Position{Codec: PositionCodec, Value: []byte(l.String())}
}
