package mysql

import (
	"fmt"
	"strings"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// PositionCodec identifies a continuous stream's position: the set of
// transactions it has read through, as MySQL prints a GTID set.
const PositionCodec = "mysql.gtid.set"

// BaselineCodec identifies a continuous stream's baseline cursors.
const BaselineCodec = "mysql.baseline"

// GTIDCodec orders GTID sets by containment. Sets read from one server only
// grow, so two positions of a stream always compare.
type GTIDCodec struct{}

// Validate checks the codec version and GTID set syntax.
func (GTIDCodec) Validate(p filament.Position) error {
	_, err := parsePosition(p)
	return err
}

// Canonicalize returns the set as MySQL prints it, with merged intervals.
func (GTIDCodec) Canonicalize(p filament.Position) (filament.Position, error) {
	set, err := parsePosition(p)
	if err != nil {
		return filament.Position{}, err
	}
	return gtidPosition(set), nil
}

// Compare orders a set before one that contains it. Sets that each hold a
// transaction the other lacks are incomparable.
func (GTIDCodec) Compare(a, b filament.Position) (filament.PositionOrder, error) {
	if a.Codec != b.Codec || a.Version != b.Version {
		return filament.PositionIncomparable, nil
	}
	x, err := parsePosition(a)
	if err != nil {
		return filament.PositionIncomparable, err
	}
	y, err := parsePosition(b)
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
func (*Source) Lookup(name string, version int) (filament.PositionCodec, error) {
	switch {
	case name == PositionCodec && version == 0:
		return GTIDCodec{}, nil
	case name == BaselineCodec && version == 0:
		return streamkit.BaselineCursorCodec{Name: BaselineCodec}, nil
	}
	return nil, fmt.Errorf("%w: %s v%d", streamkit.ErrUnknownCodec, name, version)
}

func parsePosition(p filament.Position) (*gomysql.MysqlGTIDSet, error) {
	if p.Codec != PositionCodec || p.Version != 0 {
		return nil, fmt.Errorf("mysql: unsupported position codec %s v%d", p.Codec, p.Version)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	set, err := gomysql.ParseMysqlGTIDSet(strings.ReplaceAll(string(p.Value), "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("mysql: position %q: %w", p.Value, err)
	}
	return set.(*gomysql.MysqlGTIDSet), nil
}

func gtidPosition(set gomysql.GTIDSet) filament.Position {
	return filament.Position{Codec: PositionCodec, Value: []byte(set.String())}
}
