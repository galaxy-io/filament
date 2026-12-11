package alchemy

import (
	"errors"
	"fmt"

	"github.com/galaxy-io/filament"
)

type config struct {
	function string
	keys     []string
	params   map[string]any
}

func parse(cfg filament.Config) (config, error) {
	c := config{function: cfg.String("function")}
	if c.function == "" {
		return config{}, errors.New("alchemy: function is required")
	}
	raw := cfg.Raw()
	switch keys := raw["primary_key"].(type) {
	case nil:
	case []string:
		c.keys = keys
	case []any:
		for _, v := range keys {
			key, ok := v.(string)
			if !ok || key == "" {
				return config{}, fmt.Errorf("alchemy: primary_key holds %v, want column names", v)
			}
			c.keys = append(c.keys, key)
		}
	default:
		return config{}, errors.New("alchemy: primary_key must be a list of column names")
	}
	switch params := raw["parameters"].(type) {
	case nil:
	case map[string]any:
		c.params = params
	default:
		return config{}, errors.New("alchemy: parameters must be an object")
	}
	return c, nil
}
