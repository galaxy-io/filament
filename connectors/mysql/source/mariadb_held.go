package mysql

// A MariaDB transaction's row events are held until it ends. Once one also
// wrote a table that cannot roll back, the binlog keeps the changes it rolled
// back, followed by the ROLLBACK or ROLLBACK TO that took them back, so none
// can be delivered before then.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-mysql-org/go-mysql/replication"
	"golang.org/x/text/unicode/norm"
)

// heldInMemory is how many bytes of events a transaction holds in memory before
// they move to a temporary file.
const heldInMemory = 16 << 20

// heldRows is the table map and rows events of the captured tables in the
// MariaDB transaction being read, as the server sent them.
type heldRows struct {
	// format is the event that describes the binlog's layout, which reading
	// the held events back needs.
	format []byte
	limit  int // bytes to hold in memory, heldInMemory when zero
	mem    []byte
	// file holds the events in place of mem once they outgrow it. Its name is
	// removed at once, so a reader that stops mid-transaction leaves nothing.
	file  *os.File
	end   heldMark
	marks map[string]heldMark // end at each savepoint
}

// heldMark is how much is held: bytes and events.
type heldMark struct {
	size   int64
	events int
}

// holdCaptured holds ev, which maps or changes table, if table is captured and
// wanted says the transaction's changes to it are still to be delivered. A
// transaction read again is then not held only to be dropped.
func holdCaptured[V any](s *Source, h *heldRows, captured map[string]V, wanted func(string) bool, table *replication.TableMapEvent, ev *replication.BinlogEvent) error {
	name, ok := capturedName(s, captured, string(table.Table))
	if !ok || !s.inDatabase(string(table.Schema)) || !wanted(name) {
		return nil
	}
	if err := h.add(ev.RawData); err != nil {
		return s.flavor.errorf("hold the changes to %s until their transaction ends: %w", table.Table, err)
	}
	return nil
}

func (h *heldRows) add(event []byte) error {
	if h.file == nil && len(h.mem)+len(event) <= cmp.Or(h.limit, heldInMemory) {
		h.mem = append(h.mem, event...)
	} else {
		if h.file == nil {
			if err := h.spill(); err != nil {
				return err
			}
		}
		if _, err := h.file.WriteAt(event, h.end.size); err != nil {
			return err
		}
	}
	h.end.size += int64(len(event))
	h.end.events++
	return nil
}

// spill moves the events held in memory to a temporary file.
func (h *heldRows) spill() error {
	file, err := os.CreateTemp("", "filament-binlog-*")
	if err != nil {
		return err
	}
	_ = os.Remove(file.Name())
	h.file = file
	_, err = file.WriteAt(h.mem, 0)
	h.mem = nil
	return err
}

// statement follows a statement of the transaction, which may mark a
// savepoint or take back what was held.
func (h *heldRows) statement(query string) error {
	q := strings.ToUpper(strings.TrimSpace(query))
	if name, ok := strings.CutPrefix(q, "SAVEPOINT "); ok {
		if h.marks == nil {
			h.marks = map[string]heldMark{}
		}
		h.marks[savepointName(name)] = h.end
		return nil
	}
	switch name, ok := strings.CutPrefix(q, "ROLLBACK TO "); {
	case ok:
		mark, found := h.savepoint(savepointName(name))
		if !found && h.end.events > 0 {
			return fmt.Errorf("the savepoint of %s cannot be told from the names the binlog logged, so the rows it took back are unknown; give each savepoint of a transaction a name that differs from the others in more than case and accents, spell it the same way in both statements, then resync from a new position", strings.TrimSpace(query))
		}
		h.end = mark
	case q == "ROLLBACK":
		h.end = heldMark{}
	default:
		return nil
	}
	maps.DeleteFunc(h.marks, func(_ string, m heldMark) bool { return m.size > h.end.size })
	if h.file == nil {
		h.mem = h.mem[:h.end.size]
	}
	return nil
}

// savepoint is what was held at the savepoint name, if the logged names tell
// which that is. The server logs a plain ROLLBACK when a savepoint precedes
// every change, so the one a ROLLBACK TO names was logged.
func (h *heldRows) savepoint(name string) (heldMark, bool) {
	mark, found := h.marks[name]
	if !found {
		return heldMark{}, false
	}
	for other, later := range h.marks {
		if other != name && later.size > mark.size && mayBeSame(other, name) {
			return heldMark{}, false
		}
	}
	return mark, true
}

// mayBeSame reports whether the server might take two savepoint names for one.
// Some versions compare them a character at a time, ignoring case and accents.
func mayBeSame(a, b string) bool { return foldName(a) == foldName(b) }

// foldName is name with each letter reduced to the one it is compared as.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case 'ß':
			return 'S'
		case 'ϲ', 'Ϲ':
			return 'Σ'
		}
		if base, _ := utf8.DecodeRuneInString(norm.NFD.String(string(r))); unicode.In(base, unicode.Latin, unicode.Greek, unicode.Cyrillic) {
			r = base
		}
		return unicode.ToUpper(r)
	}, name)
}

// savepointName is a savepoint's name without its quotes, which the server
// writes as the session's settings were at each statement.
func savepointName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '`' || s[0] == '"') && s[len(s)-1] == s[0] {
		quote := s[:1]
		s = strings.ReplaceAll(s[1:len(s)-1], quote+quote, quote)
	}
	return s
}

// replay reads the held events back, decoding them as cfg's connection would,
// gives each rows event to fn, and then holds nothing.
func (h *heldRows) replay(ctx context.Context, cfg replication.BinlogSyncerConfig, fn func(replication.EventType, *replication.RowsEvent) error) error {
	defer h.reset()
	if h.end.events == 0 {
		return nil
	}
	var held io.Reader = bytes.NewReader(h.mem)
	if h.file != nil {
		held = bufio.NewReader(io.NewSectionReader(h.file, 0, h.end.size))
	}
	parser := replication.NewBinlogParser()
	parser.SetFlavor(cfg.Flavor)
	parser.SetUseDecimal(cfg.UseDecimal)
	parser.SetParseTime(cfg.ParseTime)
	parser.SetTimestampStringLocation(cfg.TimestampStringLocation)

	read := 0
	// The parser wraps what its callback returns, so fn's error is kept aside.
	var failed error
	err := parser.ParseReader(io.MultiReader(bytes.NewReader(h.format), held), func(ev *replication.BinlogEvent) error {
		if ev.Header.EventType == replication.FORMAT_DESCRIPTION_EVENT {
			return nil
		}
		read++
		if e, ok := ev.Event.(*replication.RowsEvent); ok {
			if failed = ctx.Err(); failed == nil {
				failed = fn(ev.Header.EventType, e)
			}
		}
		return failed
	})
	switch {
	case failed != nil:
		return failed
	case err != nil:
		return fmt.Errorf("read back the held changes: %w", err)
	case read != h.end.events:
		// The parser passes over a rows event whose table map it lacks.
		return fmt.Errorf("read back %d of %d held events", read, h.end.events)
	}
	return nil
}

// reset lets go of the transaction's events.
func (h *heldRows) reset() {
	if h.file != nil {
		_ = h.file.Close()
		// Where an open file's name cannot be removed, it is removed now.
		_ = os.Remove(h.file.Name())
		h.file = nil
	}
	h.mem, h.end, h.marks = h.mem[:0], heldMark{}, nil
}

// decodeRowsHeader reads which table a rows event changes. Its rows are
// decoded when its transaction is read back.
func decodeRowsHeader(e *replication.RowsEvent, data []byte) error {
	_, err := e.DecodeHeader(data)
	return err
}
