package sqlserver

// A cursor start value begins the first incremental run after a value
// instead of a backfill.

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
)

// CursorStart reports that PlanIncremental takes a start value.
func (s *Source) CursorStart() bool { return true }

// ref is the SQL a read orders and filters by: the column of alias t.
func (k keyColumn) ref() string { return "t." + quoteIdent(k.name) }

// normalizeStart validates a configured start value against the cursor's
// type and returns it in checkpoint text, the form a read writes, so a start
// of 2024-01-01 and the plan it produced compare equal on the next run. A
// rowversion takes hex (0x00000000000007D1) or a decimal integer.
func (s *Source) normalizeStart(ctx context.Context, k keyColumn, start string) (string, error) {
	start = strings.TrimSpace(start)
	var arg any = start
	target := k.decl
	if isBinaryDecl(k.decl) {
		b, err := parseBinaryStart(start)
		if err != nil {
			return "", err
		}
		arg, target = b, "binary(8)"
	}
	rows, err := queryKeys(ctx, s.db, "SELECT CAST(@p1 AS "+target+")", arg)
	if err != nil {
		return "", fmt.Errorf("cursor start %q is not a %s: %w", start, k.decl, err)
	}
	if len(rows) != 1 || len(rows[0]) != 1 {
		return "", fmt.Errorf("cursor start %q is not a %s", start, k.decl)
	}
	return rows[0][0], nil
}

func parseBinaryStart(start string) ([]byte, error) {
	var n *big.Int
	if h, ok := strings.CutPrefix(strings.ToLower(start), "0x"); ok {
		if len(h)%2 == 1 {
			h = "0" + h
		}
		b, err := hex.DecodeString(h)
		if err != nil || len(b) > 8 {
			return nil, fmt.Errorf("cursor start %q is not an 8-byte hex rowversion", start)
		}
		n = new(big.Int).SetBytes(b)
	} else if v, ok := new(big.Int).SetString(start, 10); ok && v.Sign() >= 0 && v.BitLen() <= 64 {
		n = v
	} else {
		return nil, fmt.Errorf("cursor start %q is not a rowversion; use hex such as 0x00000000000007D1 or an integer", start)
	}
	return n.FillBytes(make([]byte, 8)), nil
}
