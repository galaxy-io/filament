package mysql

import (
	"maps"
	"slices"
	"strings"
)

// capturedRows follows the captured rows of the MariaDB transaction being read.
// Once a transaction also wrote a table that cannot roll back, MariaDB keeps
// the changes it rolled back in the binlog, followed by the ROLLBACK or
// ROLLBACK TO that took them back.
type capturedRows struct {
	n     int
	last  map[string]int // rows read once each table's latest was
	marks map[string]int // rows read before each savepoint
}

func (c *capturedRows) add(table string, n int) {
	if n <= 0 {
		return
	}
	if c.last == nil {
		c.last = map[string]int{}
	}
	c.n += n
	c.last[table] = c.n
}

// statement follows query and returns the tables whose captured rows it takes
// back, or none.
func (c *capturedRows) statement(query string) string {
	q := strings.ToUpper(strings.TrimSpace(query))
	if name, ok := strings.CutPrefix(q, "SAVEPOINT "); ok {
		if c.marks == nil {
			c.marks = map[string]int{}
		}
		c.marks[name] = c.n
		return ""
	}
	since := 0
	if name, ok := strings.CutPrefix(q, "ROLLBACK TO "); ok {
		since = c.marks[name]
	} else if q != "ROLLBACK" {
		return ""
	}
	var undone []string
	for _, table := range slices.Sorted(maps.Keys(c.last)) {
		if c.last[table] > since {
			undone = append(undone, table)
		}
	}
	return strings.Join(undone, ", ")
}

func (f flavor) errRolledBack(table string) error {
	return f.errorf("changes to %s were rolled back but stayed in the binlog, because their transaction also wrote a table that cannot roll back; resync from a new position", table)
}
