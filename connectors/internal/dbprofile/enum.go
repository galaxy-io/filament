package dbprofile

import (
	"errors"
	"strconv"
	"strings"
)

var errEnum = errors.New("invalid enum declaration")

// EnumLabels parses quoted SQL labels and ClickHouse's numbered labels.
// Preserve case, embedded quotes, commas, and empty strings.
func EnumLabels(typ string) ([]string, error) {
	return enumLabels(typ, false)
}

// MySQLEnumLabels decodes the quoted escapes in information_schema.COLUMNS.
// DuckDB uses the same surrounding syntax but keeps literal backslashes.
func MySQLEnumLabels(typ string) ([]string, error) {
	return enumLabels(typ, true)
}

func enumLabels(typ string, mysql bool) ([]string, error) {
	name, body, ok := strings.Cut(typ, "(")
	if !ok || !strings.HasSuffix(body, ")") {
		return nil, errEnum
	}
	numbered := name == "Enum8" || name == "Enum16"
	rest := strings.TrimSpace(strings.TrimSuffix(body, ")"))
	var labels []string
	for strings.HasPrefix(rest, "'") {
		label, tail, err := quotedLabel(rest[1:], numbered, mysql)
		if err != nil {
			return nil, err
		}
		labels = append(labels, label)
		rest = strings.TrimSpace(tail)
		if numbered {
			if !strings.HasPrefix(rest, "=") {
				return nil, errEnum
			}
			index, _, _ := strings.Cut(rest[1:], ",")
			if _, err := strconv.ParseInt(strings.TrimSpace(index), 10, 16); err != nil {
				return nil, errEnum
			}
			rest = rest[len(index)+1:]
		}
		if rest == "" {
			return labels, nil
		}
		if !strings.HasPrefix(rest, ",") {
			return nil, errEnum
		}
		rest = strings.TrimSpace(rest[1:])
	}
	return nil, errEnum
}

func quotedLabel(s string, numbered, mysql bool) (string, string, error) {
	var label strings.Builder
	for s != "" {
		c := s[0]
		s = s[1:]
		switch {
		case c == 39:
			if !strings.HasPrefix(s, "'") {
				return label.String(), s, nil
			}
			s = s[1:]
		case c == '\\' && mysql:
			if s == "" {
				return "", "", errEnum
			}
			c, s = s[0], s[1:]
			switch c {
			case '0':
				c = 0
			case 'b':
				c = '\b'
			case 'n':
				c = '\n'
			case 'r':
				c = '\r'
			case 't':
				c = '\t'
			case 'Z':
				c = 26
			}
		case c == '\\' && numbered:
			if strings.HasPrefix(s, "0") {
				label.WriteByte(0)
				s = s[1:]
				continue
			}
			r, multibyte, tail, err := strconv.UnquoteChar("\\"+s, 39)
			if err != nil {
				return "", "", errEnum
			}
			if multibyte {
				label.WriteRune(r)
			} else {
				label.WriteByte(byte(r)) //nolint:gosec // UnquoteChar returned a single byte
			}
			s = tail
			continue
		}
		label.WriteByte(c)
	}
	return "", "", errEnum
}
