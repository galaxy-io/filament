package httpapi

import (
	"errors"
	"net/url"
	"strings"
)

// redactedValue replaces secret query parameter values in error text.
const redactedValue = "REDACTED"

// redactURL renders u for error messages. It drops userinfo passwords like
// url.URL.Redacted and also masks every query parameter whose value contains a
// secret config value, since some APIs only accept a key in the query string.
func (c *Connector) redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	secrets := c.secretValues()
	if len(secrets) == 0 || u.RawQuery == "" {
		return u.Redacted()
	}
	q := u.Query()
	masked := false
	for name, values := range q {
		for i, value := range values {
			if containsAny(value, secrets) {
				values[i] = redactedValue
				masked = true
			}
		}
		q[name] = values
	}
	if !masked {
		return u.Redacted()
	}
	clone := *u
	clone.RawQuery = q.Encode()
	return clone.Redacted()
}

// redactTransportError masks secrets in the URL that net/http embeds in
// transport errors.
func (c *Connector) redactTransportError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	parsed, parseErr := url.Parse(urlErr.URL)
	if parseErr != nil {
		return err
	}
	redacted := *urlErr
	redacted.URL = c.redactURL(parsed)
	return &redacted
}

// secretValues returns the non-empty values of config fields declared secret.
func (c *Connector) secretValues() []string {
	if c.manifest == nil {
		return nil
	}
	var out []string
	for name, spec := range c.manifest.Config {
		if spec.Type != "secret" {
			continue
		}
		if value := c.creds[name]; value != "" {
			out = append(out, value)
		}
	}
	return out
}

func containsAny(s string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
