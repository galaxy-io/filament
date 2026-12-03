package pagination

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// linkHeaderPaginator follows RFC 8288 Link headers. The next URL is the
// target of the link whose rel names the configured relation. Stops when no
// such link is present.
type linkHeaderPaginator struct {
	rel string
}

func newLinkHeader(spec manifest.PaginationSpec) *linkHeaderPaginator {
	rel := spec.Rel
	if rel == "" {
		rel = "next"
	}
	return &linkHeaderPaginator{rel: rel}
}

func (p *linkHeaderPaginator) Initial() State { return State{} }

func (p *linkHeaderPaginator) Apply(req *http.Request, s State) (map[string]any, error) {
	if s.NextURL == "" {
		return nil, nil
	}
	resolved, err := resolveNextURL(req.URL, s.NextURL)
	if err != nil {
		return nil, fmt.Errorf("link_header: %w", err)
	}
	req.URL = resolved
	req.Host = resolved.Host
	return nil, nil
}

func (p *linkHeaderPaginator) Next(resp *http.Response, _ map[string]any, _ int) (State, error) {
	for _, link := range resp.Header.Values("Link") {
		if next := parseLinkHeader(link, p.rel); next != "" {
			return State{NextURL: next}, nil
		}
	}
	return State{Done: true}, nil
}

// parseLinkHeader returns the URL whose rel parameter names targetRel.
// RFC 8288 lets rel hold a space separated list of relation types, compares
// registered names without case, and allows commas and semicolons inside
// quoted parameter values, so the header is scanned link by link instead of
// being split on commas.
func parseLinkHeader(header, targetRel string) string {
	rest := header
	for {
		rest = strings.TrimLeft(rest, " \t,")
		if rest == "" {
			return ""
		}
		if rest[0] != '<' {
			// Recover at the next link target rather than giving up on
			// the whole header.
			next := strings.IndexByte(rest, '<')
			if next < 0 {
				return ""
			}
			rest = rest[next:]
			continue
		}
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			return ""
		}
		urlPart := rest[1:end]
		rel, next := parseLinkParams(rest[end+1:])
		if urlPart != "" && relMatches(rel, targetRel) {
			return urlPart
		}
		rest = next
	}
}

// parseLinkParams reads the parameters after a link target and returns the
// first rel value it finds plus the input left after this link value. A
// malformed parameter ends the scan and keeps any rel already read.
func parseLinkParams(s string) (string, string) {
	rel := ""
	relSeen := false
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return rel, s
		}
		if s[0] == ',' {
			return rel, s[1:]
		}
		if s[0] != ';' {
			return rel, s
		}
		name, rest, ok := scanToken(strings.TrimLeft(s[1:], " \t"))
		if !ok {
			return rel, rest
		}
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" || rest[0] != '=' {
			s = rest
			continue
		}
		value, rest, ok := scanParamValue(strings.TrimLeft(rest[1:], " \t"))
		if !ok {
			return rel, ""
		}
		if !relSeen && strings.EqualFold(name, "rel") {
			rel = value
			relSeen = true
		}
		s = rest
	}
}

// scanToken reads an RFC 7230 token from the front of s.
func scanToken(s string) (string, string, bool) {
	i := 0
	for i < len(s) && isTokenChar(s[i]) {
		i++
	}
	if i == 0 {
		return "", s, false
	}
	return s[:i], s[i:], true
}

func isTokenChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// scanParamValue reads a quoted string or a bare value from the front of s.
// Quoted strings may hold commas and semicolons and escape the next byte
// with a backslash. An unterminated quoted string is not a value.
func scanParamValue(s string) (string, string, bool) {
	if s == "" {
		return "", s, false
	}
	if s[0] != '"' {
		i := 0
		for i < len(s) && s[i] != ';' && s[i] != ',' && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		if i == 0 {
			return "", s, false
		}
		return s[:i], s[i:], true
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				return "", "", false
			}
			b.WriteByte(s[i+1])
			i++
		case '"':
			return b.String(), s[i+1:], true
		default:
			b.WriteByte(s[i])
		}
	}
	return "", "", false
}

// relMatches reports whether the rel value names targetRel. The value is a
// whitespace separated list of relation types. Registered names compare
// without case, while URI relation types compare exactly.
func relMatches(rel, targetRel string) bool {
	for _, token := range strings.Fields(rel) {
		if relTokenMatches(token, targetRel) {
			return true
		}
	}
	return false
}

func relTokenMatches(token, targetRel string) bool {
	// A registered relation name never holds a colon, so a token with one
	// is a URI relation type and compares exactly.
	if strings.Contains(token, ":") || strings.Contains(targetRel, ":") {
		return token == targetRel
	}
	return strings.EqualFold(token, targetRel)
}
