package sink

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/sqs/internal/client"
)

const (
	defaultMaxRetries = 5
	maxAllowedRetries = 20
	defaultTimeout    = 30 * time.Second
)

type config struct {
	queueURL       string
	isFIFO         bool
	messageGroupID string
	groupIDField   string
	maxRetries     int
	timeout        time.Duration
}

// Validate checks connection settings independently of pipeline settings.
func (*Sink) Validate(cfg filament.Config) error { return client.Validate(cfg) }

func resolve(cfg filament.Config, tenant string) (config, error) {
	c := config{
		queueURL:       strings.TrimSpace(cfg.String("queue_url")),
		messageGroupID: strings.TrimSpace(cfg.String("message_group_id")),
		groupIDField:   strings.TrimSpace(cfg.String("group_id_field")),
		maxRetries:     defaultMaxRetries,
		timeout:        defaultTimeout,
	}
	if c.queueURL == "" {
		return c, fmt.Errorf("sqs sink: queue_url is required")
	}
	parsed, err := url.Parse(c.queueURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.Path == "" || parsed.Path == "/" {
		return c, fmt.Errorf("sqs sink: invalid queue_url %q", c.queueURL)
	}
	c.isFIFO = strings.HasSuffix(parsed.Path, ".fifo")
	if c.messageGroupID == "" {
		c.messageGroupID = "{resource}"
	}
	c.messageGroupID = strings.NewReplacer(
		"{{tenant}}", tenant,
		"{tenant}", tenant,
	).Replace(c.messageGroupID)

	if cfg.Has("max_retries") {
		var v int
		if raw := strings.TrimSpace(cfg.String("max_retries")); raw != "" {
			parsedRetries, err := strconv.Atoi(raw)
			if err != nil {
				return c, fmt.Errorf("sqs sink: max_retries must be between 0 and %d", maxAllowedRetries)
			}
			v = parsedRetries
		} else {
			v = cfg.Int("max_retries")
		}
		if v < 0 || v > maxAllowedRetries {
			return c, fmt.Errorf("sqs sink: max_retries must be between 0 and %d", maxAllowedRetries)
		}
		c.maxRetries = v
	}
	if cfg.Has("publish_timeout") {
		raw := strings.TrimSpace(cfg.String("publish_timeout"))
		if raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return c, fmt.Errorf("sqs sink: publish_timeout must be a positive duration")
			}
			c.timeout = d
		}
	}
	return c, nil
}

func (c config) expandGroupID(resource string) string {
	out := strings.NewReplacer(
		"{{resource}}", resource,
		"{resource}", resource,
	).Replace(c.messageGroupID)
	if out == "" {
		return ""
	}
	if isValidSQSGroupID(out) {
		return out
	}
	sum := sha256.Sum256([]byte(out))
	return hex.EncodeToString(sum[:])
}

// isValidSQSGroupID reports whether s satisfies AWS SQS MessageGroupId rules:
// 1..128 printable ASCII bytes without whitespace or control characters.
func isValidSQSGroupID(s string) bool {
	if s == "" || len(s) > maxGroupIDBytes {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7E {
			return false
		}
	}
	return true
}
