package mysql

import (
	"fmt"
	"strings"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/mysql/internal/mariadb"
)

// flavor is the server a source reads, for the places where a server that
// speaks MySQL's protocol differs from MySQL. The zero value is MySQL.
type flavor uint8

const (
	flavorMySQL flavor = iota
	flavorMariaDB
)

// name is the connector's name. It is also the binlog dialect the replication
// client speaks and the engine of the schemas the source reports.
func (f flavor) name() string {
	if f == flavorMariaDB {
		return mariadb.Name
	}
	return "mysql"
}

// pageSizeQuery reads the InnoDB page size. MariaDB has no
// performance_schema table of global variables.
func (f flavor) pageSizeQuery() string {
	if f == flavorMariaDB {
		return "SELECT @@global.innodb_page_size"
	}
	return `SELECT CAST(VARIABLE_VALUE AS UNSIGNED) FROM performance_schema.global_variables
	WHERE VARIABLE_NAME = 'innodb_page_size'`
}

// positionCodec names the codec of a continuous stream's positions.
func (f flavor) positionCodec() string { return PositionCodec }

// baselineCodec names the codec of a continuous stream's baseline cursors.
func (f flavor) baselineCodec() string { return BaselineCodec }

// executedGTIDQuery reads the transactions the server has logged, the watermark
// a binlog read runs to.
func (f flavor) executedGTIDQuery() string { return "SELECT @@global.gtid_executed" }

// parseGTIDSet reads a GTID set as the server prints one.
func (f flavor) parseGTIDSet(text string) (gomysql.GTIDSet, error) {
	return gomysql.ParseMysqlGTIDSet(strings.ReplaceAll(text, "\n", ""))
}

// mergeGTIDSet adds src's transactions to dst.
func (f flavor) mergeGTIDSet(dst, src gomysql.GTIDSet) error {
	return dst.Update(src.String())
}

// parsePosition reads a continuous stream's position.
func (f flavor) parsePosition(p filament.Position) (gomysql.GTIDSet, error) {
	if p.Codec != f.positionCodec() || p.Version != 0 {
		return nil, fmt.Errorf("%s: unsupported position codec %s v%d", f.name(), p.Codec, p.Version)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	set, err := f.parseGTIDSet(string(p.Value))
	if err != nil {
		return nil, fmt.Errorf("%s: position %q: %w", f.name(), p.Value, err)
	}
	return set, nil
}

// position is the continuous stream's position at set.
func (f flavor) position(set gomysql.GTIDSet) filament.Position {
	return filament.Position{Codec: f.positionCodec(), Value: []byte(set.String())}
}
