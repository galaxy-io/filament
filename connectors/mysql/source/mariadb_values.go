package mysql

// MariaDB logs uuid, inet4, inet6 and binary(N) values as fixed-width binary
// with the trailing zero bytes left off. A query returns the first three as
// text, so the binlog renderers here restore the width and print what the
// server prints.

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// binlogFixed renders a binlog value of a width byte column: the value padded
// back to its width, then as render prints it.
func binlogFixed(width int, render func([]byte) []byte) func(any) ([]byte, error) {
	return func(v any) ([]byte, error) {
		raw := valueBytes(v)
		if len(raw) > width {
			return nil, fmt.Errorf("value of %d bytes in a column of %d", len(raw), width)
		}
		full := make([]byte, width)
		copy(full, raw)
		return render(full), nil
	}
}

// declaredWidth reads N out of a binary(N) declaration; the default is 1.
func declaredWidth(full string) int {
	_, rest, ok := strings.Cut(full, "(")
	if !ok {
		return 1
	}
	digits, _, _ := strings.Cut(rest, ")")
	n, err := strconv.Atoi(strings.TrimSpace(digits))
	if err != nil || n < 0 {
		return 1
	}
	return n
}

func rawValue(b []byte) []byte { return b }

func formatUUID(b []byte) []byte {
	h := hex.EncodeToString(b)
	return []byte(h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:])
}

func formatInet4(b []byte) []byte {
	return []byte(netip.AddrFrom4([4]byte(b)).String())
}

// formatInet6 prints an address as MariaDB does, which differs from netip: the
// first of the longest runs of zero groups prints as "::" even when it is a
// single group, and an IPv4-compatible address prints its last four bytes
// dotted, as an IPv4-mapped one does.
func formatInet6(b []byte) []byte {
	var groups [8]uint16
	for i := range groups {
		groups[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	start, length := -1, 0
	for i := 0; i < len(groups); {
		end := i
		for end < len(groups) && groups[end] == 0 {
			end++
		}
		if end-i > length {
			start, length = i, end-i
		}
		i = end + 1
	}
	var out []byte
	for i := 0; i < len(groups); i++ {
		if i == start {
			out = append(out, ':', ':')
			i += length - 1
			continue
		}
		if i > 0 && (start < 0 || i != start+length) {
			out = append(out, ':')
		}
		if i == 6 && start == 0 && (length == 6 || length == 5 && groups[5] == 0xffff) {
			return append(out, formatInet4(b[12:])...)
		}
		out = strconv.AppendUint(out, uint64(groups[i]), 16)
	}
	return out
}
