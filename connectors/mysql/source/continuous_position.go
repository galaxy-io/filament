package mysql

import (
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// PositionCodec identifies a continuous stream's position: the set of
// transactions it has read through, as MySQL prints a GTID set.
const PositionCodec = "mysql.gtid.set"

// BaselineCodec identifies a continuous stream's baseline cursors.
const BaselineCodec = "mysql.baseline"

// GTIDCodec orders GTID sets by containment. Sets read from one server only
// grow, so two positions of a stream always compare. A MariaDB set holds one
// position per replication domain.
type GTIDCodec struct{ flavor flavor }

// Validate checks the codec version and GTID set syntax.
func (c GTIDCodec) Validate(p filament.Position) error {
	_, err := c.flavor.parsePosition(p)
	return err
}

// Canonicalize returns the set as MySQL prints it, with merged intervals.
func (c GTIDCodec) Canonicalize(p filament.Position) (filament.Position, error) {
	set, err := c.flavor.parsePosition(p)
	if err != nil {
		return filament.Position{}, err
	}
	return c.flavor.position(set), nil
}

// Compare orders a set before one that contains it. Sets that each hold a
// transaction the other lacks are incomparable.
func (c GTIDCodec) Compare(a, b filament.Position) (filament.PositionOrder, error) {
	if a.Codec != b.Codec || a.Version != b.Version {
		return filament.PositionIncomparable, nil
	}
	x, err := c.flavor.parsePosition(a)
	if err != nil {
		return filament.PositionIncomparable, err
	}
	y, err := c.flavor.parsePosition(b)
	if err != nil {
		return filament.PositionIncomparable, err
	}
	switch in, out := y.Contain(x), x.Contain(y); {
	case in && out:
		return filament.PositionEqual, nil
	case in:
		return filament.PositionBefore, nil
	case out:
		return filament.PositionAfter, nil
	}
	return filament.PositionIncomparable, nil
}

// Lookup resolves the continuous stream's codecs without opening a connection.
func (s *Source) Lookup(name string, version int) (filament.PositionCodec, error) {
	switch {
	case name == s.flavor.positionCodec() && version == 0:
		return GTIDCodec{flavor: s.flavor}, nil
	case name == s.flavor.baselineCodec() && version == 0:
		return streamkit.BaselineCursorCodec{Name: name}, nil
	}
	return nil, fmt.Errorf("%w: %s v%d", streamkit.ErrUnknownCodec, name, version)
}
