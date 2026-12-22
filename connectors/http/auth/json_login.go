package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/template"
)

func init() { Register("json_login", newJSONLogin) }

// Each authenticator owns one in-memory session. Only the token pair
// returned by the most recent successful exchange may be used for renewal.
type jsonLogin struct {
	params      map[string]any
	client      http.Client
	mu          sync.Mutex // hold across exchanges because refresh tokens can be single-use
	token       sessionToken
	expiry      time.Time
	refreshBody map[string]any
	query       url.Values
}

type sessionToken struct {
	access, refresh string
}

var sessionScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~-]*$`)

func sessionOption(params map[string]any, key, fallback string) string {
	if v := strParam(params, key); v != "" {
		return v
	}
	return fallback
}

// An explicit mapping replaces the defaults, so a refresh-only grant
// never sends the access token unless the manifest requests it.
func sessionTokenNames(params map[string]any) (access, refresh string) {
	if fields, ok := params["refresh_tokens"].(map[string]any); ok {
		return strParam(fields, "access_token"), strParam(fields, "refresh_token")
	}
	if sessionOption(params, "refresh_method", "GET") == "GET" {
		return "access_token", "refresh_token"
	}
	return "", "refresh_token"
}

func newJSONLogin(params map[string]any) (Authenticator, error) {
	for _, k := range []string{"login_url", "refresh_url"} {
		raw := strParam(params, k)
		if k == "refresh_url" && raw == "" {
			for _, field := range []string{"refresh_method", "refresh_body", "refresh_query", "refresh_tokens", "refresh_token_path"} {
				if _, ok := params[field]; ok {
					return nil, fmt.Errorf("json_login: %s requires refresh_url", field)
				}
			}
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(raw, "{}") {
			return nil, fmt.Errorf("json_login: %s must be a fixed HTTPS URL", k)
		}
	}
	if body, _ := params["body"].(map[string]any); len(body) == 0 {
		return nil, fmt.Errorf("json_login: body required")
	}
	switch sessionOption(params, "login_method", "POST") {
	case "POST", "PUT":
	default:
		return nil, fmt.Errorf("json_login: unsupported login_method")
	}
	switch sessionOption(params, "refresh_method", "GET") {
	case "GET":
		if _, ok := params["refresh_body"]; ok {
			return nil, fmt.Errorf("json_login: refresh_body requires POST or PUT")
		}
	case "POST", "PUT":
	default:
		return nil, fmt.Errorf("json_login: unsupported refresh_method")
	}
	if !sessionScheme.MatchString(sessionOption(params, "header_prefix", "Bearer")) {
		return nil, fmt.Errorf("json_login: invalid header_prefix")
	}
	access, refresh := sessionTokenNames(params)
	if refresh == "" || refresh == access {
		return nil, fmt.Errorf("json_login: refresh_tokens requires distinct token names and a refresh_token")
	}
	target := "refresh_query"
	if sessionOption(params, "refresh_method", "GET") != "GET" {
		target = "refresh_body"
	}
	extra, _ := params[target].(map[string]any)
	for _, name := range []string{access, refresh} {
		if _, exists := extra[name]; name != "" && exists {
			return nil, fmt.Errorf("json_login: %s conflicts with token field %q", target, name)
		}
	}
	return &jsonLogin{
		params: params,
		client: http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (*jsonLogin) DeclaredWrites() []Write {
	return []Write{{Kind: WriteHeader, Name: "Authorization"}}
}

func (a *jsonLogin) Apply(ctx context.Context, req *http.Request, scope template.Scope) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	expired := !time.Now().Before(a.expiry)
	switch {
	case a.token.access == "" || (expired && strParam(a.params, "refresh_url") == ""):
		if err := a.login(ctx, scope); err != nil {
			return err
		}
	case expired:
		if err := a.refresh(ctx); err != nil {
			return err
		}
	}
	req.Header.Set("Authorization", sessionOption(a.params, "header_prefix", "Bearer")+" "+a.token.access)
	return nil
}

func (a *jsonLogin) login(ctx context.Context, scope template.Scope) error {
	body, err := template.RenderAny(a.params["body"], scope)
	if err != nil {
		return fmt.Errorf("%w: render login body", errs.ErrAuthRefresh)
	}
	extra, err := template.RenderAny(a.params["refresh_body"], scope)
	if err != nil {
		return fmt.Errorf("%w: render refresh body", errs.ErrAuthRefresh)
	}
	a.refreshBody, _ = extra.(map[string]any)
	a.query = url.Values{}
	query, _ := a.params["refresh_query"].(map[string]any)
	for k := range query {
		v, err := template.Render(strParam(query, k), scope)
		if err != nil {
			return fmt.Errorf("%w: render refresh query", errs.ErrAuthRefresh)
		}
		a.query.Set(k, v)
	}
	return a.exchange(ctx, "login", sessionOption(a.params, "login_method", "POST"), body, nil)
}

func (a *jsonLogin) refreshRejected(ctx context.Context, rejected string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token.access != rejected {
		return nil
	}
	if strParam(a.params, "refresh_url") == "" {
		// The request replay calls Apply with the original credential scope.
		a.token = sessionToken{}
		return nil
	}
	return a.refresh(ctx)
}

func (a *jsonLogin) refresh(ctx context.Context) error {
	method := sessionOption(a.params, "refresh_method", "GET")
	access, refresh := sessionTokenNames(a.params)
	var body map[string]any
	query := a.query
	if method == "GET" {
		query = maps.Clone(a.query)
		query.Set(refresh, a.token.refresh)
		if access != "" {
			query.Set(access, a.token.access)
		}
	} else {
		body = make(map[string]any, len(a.refreshBody)+2)
		maps.Copy(body, a.refreshBody)
		body[refresh] = a.token.refresh
		if access != "" {
			body[access] = a.token.access
		}
	}
	// A lost response may have consumed the refresh token. Never replay it.
	a.token = sessionToken{}
	return a.exchange(ctx, "refresh", method, body, query)
}

func (a *jsonLogin) exchange(ctx context.Context, step, method string, body any, query url.Values) error {
	var reader io.Reader
	if method != http.MethodGet {
		payload, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%w: encode %s body", errs.ErrAuthRefresh, step)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, strParam(a.params, step+"_url"), reader)
	if err != nil {
		return fmt.Errorf("%w: invalid %s request", errs.ErrAuthRefresh, step)
	}
	if len(query) > 0 {
		q := req.URL.Query()
		maps.Copy(q, query)
		req.URL.RawQuery = q.Encode()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	// Transport errors can include the full query. Never surface those or
	// endpoint response bodies in logs or user-facing errors.
	if err != nil {
		if err := req.Context().Err(); err != nil {
			return err
		}
		return fmt.Errorf("%w: session request failed", errs.ErrAuthRefresh)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: session endpoint returned HTTP %d", errs.ErrAuthRefresh, resp.StatusCode)
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(b) > limit {
		return fmt.Errorf("%w: invalid session response", errs.ErrAuthRefresh)
	}
	return a.acceptTokens(b)
}

func (a *jsonLogin) acceptTokens(b []byte) error {
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return fmt.Errorf("%w: invalid session envelope", errs.ErrAuthRefresh)
	}
	root, err := paths.Value(obj, strParam(a.params, "token_field"))
	if err != nil {
		return fmt.Errorf("%w: missing session envelope", errs.ErrAuthRefresh)
	}
	read := func(key, fallback string) string {
		v, _ := paths.Value(root, sessionOption(a.params, key, fallback))
		s, _ := v.(string)
		return s
	}
	token := sessionToken{access: read("access_token_path", "access_token")}
	if strParam(a.params, "refresh_url") != "" {
		token.refresh = read("refresh_token_path", "refresh_token")
		if strings.TrimSpace(token.refresh) == "" {
			return fmt.Errorf("%w: missing refresh token", errs.ErrAuthRefresh)
		}
	}
	seconds, err := paths.Int(root, sessionOption(a.params, "expires_in_path", "expires_in"))
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	if err != nil || seconds <= 0 || seconds > maxSeconds || strings.TrimSpace(token.access) == "" || strings.ContainsAny(token.access, "\r\n") {
		return fmt.Errorf("%w: invalid session token or lifetime", errs.ErrAuthRefresh)
	}
	ttl := time.Duration(seconds) * time.Second
	a.expiry = time.Now().Add(ttl - min(ttl/10, 30*time.Second))
	a.token = token
	return nil
}
