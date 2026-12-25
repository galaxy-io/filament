package delta

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
)

const (
	storageS3    = "s3"
	storageGCS   = "gcs"
	storageLocal = "local"

	authInstanceProfile = "instance_profile"
	authIAMCredentials  = "iam_credentials"
)

// storageConfig is where tables live and how to reach it.
type storageConfig struct {
	kind            string
	bucket          string
	directory       string
	region          string
	endpoint        string
	pathStyle       bool
	authMethod      string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
}

// parseStorage reads the connection's storage settings.
func parseStorage(cfg filament.Config) (storageConfig, error) {
	out := storageConfig{
		kind:            strings.TrimSpace(cfg.String("storage")),
		bucket:          strings.TrimSpace(cfg.String("bucket")),
		directory:       strings.TrimSpace(cfg.String("directory")),
		region:          strings.TrimSpace(cfg.String("region")),
		endpoint:        strings.TrimSpace(cfg.String("endpoint")),
		authMethod:      strings.TrimSpace(cfg.String("auth_method")),
		accessKeyID:     cfg.Secret("access_key_id"),
		secretAccessKey: cfg.Secret("secret_access_key"),
		sessionToken:    cfg.Secret("session_token"),
	}
	if out.kind == "" {
		out.kind = storageS3
	}
	switch out.kind {
	case storageS3, storageGCS:
		if out.bucket == "" {
			return storageConfig{}, fmt.Errorf("bucket is required for %s storage", out.kind)
		}
	case storageLocal:
		if out.directory == "" || !filepath.IsAbs(out.directory) {
			return storageConfig{}, fmt.Errorf("directory must be an absolute path for local storage")
		}
		return out, nil
	default:
		return storageConfig{}, fmt.Errorf("unsupported storage %q", out.kind)
	}
	if out.kind == storageGCS {
		return out, nil
	}
	if out.authMethod == "" {
		out.authMethod = authInstanceProfile
	}
	credentials := out.accessKeyID != "" || out.secretAccessKey != "" || out.sessionToken != ""
	switch out.authMethod {
	case authInstanceProfile:
		if credentials {
			return storageConfig{}, fmt.Errorf("IAM credential fields require auth_method %q", authIAMCredentials)
		}
	case authIAMCredentials:
		if out.accessKeyID == "" || out.secretAccessKey == "" {
			return storageConfig{}, fmt.Errorf("access_key_id and secret_access_key are required for auth_method %q", authIAMCredentials)
		}
	default:
		return storageConfig{}, fmt.Errorf("unsupported auth_method %q", out.authMethod)
	}
	out.pathStyle = out.endpoint != ""
	if cfg.Has("path_style") {
		out.pathStyle = cfg.Bool("path_style")
	}
	return out, nil
}

// parsePrefix reads the pipeline's folder for its tables.
func parsePrefix(cfg filament.Config) (string, error) {
	prefix := strings.Trim(strings.TrimSpace(cfg.String("prefix")), "/")
	if prefix == "" {
		return "", nil
	}
	for _, segment := range strings.Split(prefix, "/") {
		if err := checkSegment(segment); err != nil {
			return "", fmt.Errorf("prefix %q: %w", prefix, err)
		}
	}
	return prefix, nil
}

// blobEscape is the escape sequence the local blob driver decodes in names.
var blobEscape = regexp.MustCompile(`__0x[0-9a-fA-F]+__`)

// checkSegment rejects a path segment that would not name a folder of its
// own.
func checkSegment(segment string) error {
	switch {
	case segment == "", segment == ".", segment == "..":
		return fmt.Errorf("%q is not a folder name", segment)
	case strings.ContainsAny(segment, `/\`):
		return fmt.Errorf("%q has a path separator", segment)
	// A local directory reads through fileblob, which escapes these, while
	// commits link the raw path. Refusing them keeps both on one file.
	case strings.HasSuffix(segment, ".."):
		return fmt.Errorf("%q ends with \"..\"", segment)
	// fileblob also decodes a literal escape such as __0x61__ when it lists a
	// folder, so a listing would not find the folder a commit made.
	case blobEscape.MatchString(segment):
		return fmt.Errorf("%q has an escape sequence like __0x61__", segment)
	case strings.ContainsFunc(segment, func(r rune) bool { return r < 0x20 }):
		return fmt.Errorf("%q has a control character", segment)
	}
	return nil
}

// commitInterval reads commit_interval, the default when unset.
func commitInterval(cfg filament.Config) (time.Duration, error) {
	if v := cfg.Raw()["commit_interval"]; v == nil || v == "" {
		return defaultCommitInterval, nil
	}
	interval := cfg.Duration("commit_interval")
	if interval <= 0 {
		return 0, fmt.Errorf("commit_interval must be a positive duration")
	}
	return interval, nil
}
