package httpapi

import (
	"encoding/json"
	"net/url"
	"strconv"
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

// redactText masks secret values in error text, including escaped JSON strings.
func (c *Connector) redactText(s string) string {
	secrets := c.secretValues()
	if len(secrets) == 0 {
		return s
	}
	forms := make([]string, 0, 7*len(secrets))
	for _, secret := range secrets {
		query := url.QueryEscape(secret)
		encoded, _ := json.Marshal(secret) // marshaling a string cannot fail
		quoted := strconv.Quote(secret)
		forms = append(forms, secret, query, strings.ReplaceAll(query, "+", "%20"), url.PathEscape(secret),
			string(encoded[1:len(encoded)-1]), quoted[1:len(quoted)-1],
			strings.ReplaceAll(quoted[1:len(quoted)-1], "/", `\/`))
	}
	// Decode valid JSON first. A server may choose any legal spelling for a
	// string, including mixed literal and Unicode escapes that cannot be listed.
	if json.Valid([]byte(s)) {
		var value any
		decoder := json.NewDecoder(strings.NewReader(s))
		decoder.UseNumber()
		if decoder.Decode(&value) == nil {
			if encoded, err := json.Marshal(redactJSONValue(value, forms)); err == nil {
				return string(encoded)
			}
		}
	}
	return redactForms(s, forms)
}

func redactJSONValue(value any, forms []string) any {
	switch v := value.(type) {
	case string:
		return redactForms(v, forms)
	case map[string]any:
		redacted := make(map[string]any, len(v))
		for key, child := range v {
			redacted[redactForms(key, forms)] = redactJSONValue(child, forms)
		}
		return redacted
	case []any:
		for i := range v {
			v[i] = redactJSONValue(v[i], forms)
		}
		return v
	case json.Number:
		if masked := redactForms(string(v), forms); masked != string(v) {
			return masked
		}
	case bool:
		if masked := redactForms(strconv.FormatBool(v), forms); masked != strconv.FormatBool(v) {
			return masked
		}
	case nil:
		if masked := redactForms("null", forms); masked != "null" {
			return masked
		}
	}
	return value
}

// redactForms marks matches in the original input, then masks their union.
// A replacement can never be scanned again or hide part of an overlapping match.
func redactForms(s string, forms []string) string {
	var covered []bool
	for _, form := range forms {
		if form == "" {
			continue
		}
		for start := 0; start < len(s); {
			index := strings.Index(s[start:], form)
			if index < 0 {
				break
			}
			index += start
			if covered == nil {
				covered = make([]bool, len(s))
			}
			for i := index; i < index+len(form); i++ {
				covered[i] = true
			}
			start = index + 1
		}
	}
	if covered == nil {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if !covered[i] {
			out.WriteByte(s[i])
			i++
			continue
		}
		out.WriteString(redactedValue)
		for i < len(s) && covered[i] {
			i++
		}
	}
	return out.String()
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
