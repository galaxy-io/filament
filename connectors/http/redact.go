package httpapi

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// redactedValue replaces secret config values in error text.
const redactedValue = "REDACTED"

// redactURL renders u for error messages. It drops userinfo passwords like
// url.URL.Redacted and also masks every secret config value in the rest of
// the URL, since some APIs only accept a key in the query string.
func (c *Connector) redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	return c.redactText(u.Redacted())
}

// redactTransportError masks secret config values in a transport error. net/http
// embeds the request URL, and sometimes a server's redirect target, in the
// text. The original error stays in the chain for errors.Is and errors.As.
func (c *Connector) redactTransportError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	redacted := c.redactText(msg)
	if redacted == msg {
		return err
	}
	return &redactedError{msg: redacted, err: err}
}

// redactText replaces each secret config value in s, raw or URL-escaped.
func (c *Connector) redactText(s string) string {
	secrets := c.secretValues()
	forms := make([]string, 0, 4*len(secrets))
	for _, secret := range secrets {
		forms = append(forms, secret, url.QueryEscape(secret), url.PathEscape(secret))
		// A JSON error body may escape quotes, backslashes or HTML characters.
		encoded, _ := json.Marshal(secret) // marshaling a string cannot fail
		forms = append(forms, string(encoded[1:len(encoded)-1]))
	}
	// A shorter secret may be part of a longer value or its escaped form.
	// Replace the longer form first so no suffix of the longer secret survives.
	sort.Slice(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	for _, form := range forms {
		s = strings.ReplaceAll(s, form, redactedValue)
	}
	return s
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

// redactedError carries redacted text for an error that still unwraps to the
// original cause.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
