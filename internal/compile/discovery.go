package compile

import (
	"fmt"
	"slices"
	"strings"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

// ValidatePatterns accepts a single wildcard per named template. Explicit
// tables always win and never inherit another table's resource settings.
func ValidatePatterns(edges []*ingestionv1.PipelineEdge) error {
	for _, e := range edges {
		p := e.GetIncludePattern()
		if p == "" {
			continue
		}
		if e.Resource == "" || strings.Count(p, "*") != 1 || strings.ContainsRune(p, 0) || strings.TrimSpace(p) != p {
			return fmt.Errorf("%w: table discovery requires a named resource and one * wildcard", ErrInvalid)
		}
		// A template's cursor belongs to its named table. New matches may
		// need a different cursor or a full read.
		if e.ReadMode == ingestionv1.ReadMode_READ_MODE_INCREMENTAL && !e.ReviewMatches {
			return fmt.Errorf("%w: incremental table patterns require review of new matches", ErrInvalid)
		}
		for _, other := range edges {
			if other.GetFromNode() == e.FromNode && other.GetToNode() == e.ToNode && other.GetResource() == "" {
				return fmt.Errorf("%w: cannot combine a table pattern with an all-resource edge", ErrInvalid)
			}
		}
	}
	return nil
}

// ValidatePatternSource guards both saved versions and run compilation.
func ValidatePatternSource(e *ingestionv1.PipelineEdge, connector string) error {
	if e.GetIncludePattern() != "" && connector != "postgres" && connector != "mysql" {
		return fmt.Errorf("%w: table patterns require a Postgres or MySQL source", ErrInvalid)
	}
	return nil
}

func matchTables(edges []*ingestionv1.PipelineEdge, catalog map[string][]filament.Resource, pending map[string][]string) ([]*ingestionv1.PipelineEdge, error) {
	type key struct{ from, to, name string }
	explicit := map[key]bool{}
	for _, e := range edges {
		explicit[key{e.FromNode, e.ToNode, e.Resource}] = true
	}
	out := slices.Clone(edges)
	matched := map[key]bool{}
	for _, e := range edges {
		prefix, suffix, ok := strings.Cut(e.IncludePattern, "*")
		if !ok {
			continue
		}
		var names []string
		for _, r := range catalog[e.FromNode] {
			if slices.Contains(e.IgnoredTables, r.Name) || !r.Selectable || r.Name == "" || r.Metadata[filament.ResourceMetaIngress] == filament.ResourceIngressWebhook || explicit[key{e.FromNode, e.ToNode, r.Name}] {
				continue
			}
			if len(r.Name) >= len(prefix)+len(suffix) && strings.HasPrefix(r.Name, prefix) && strings.HasSuffix(r.Name, suffix) {
				names = append(names, r.Name)
			}
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			k := key{e.FromNode, e.ToNode, name}
			if matched[k] {
				return nil, fmt.Errorf("%w: overlapping table patterns for %q", ErrInvalid, name)
			}
			matched[k] = true
			if e.ReviewMatches {
				route := routeKey(e.FromNode, e.ToNode)
				pending[route] = append(pending[route], name)
				continue
			}
			out = append(out, &ingestionv1.PipelineEdge{FromNode: e.FromNode, ToNode: e.ToNode, Resource: name, ReadMode: e.ReadMode, WriteMode: e.WriteMode})
		}
	}
	if err := ValidateDestinations(out); err != nil {
		return nil, err
	}
	return out, nil
}
