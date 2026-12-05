package source

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"

	rmq "github.com/rabbitmq/rabbitmq-stream-go-client/pkg/stream"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

// Source consumes replayable RabbitMQ Streams. Classic queue delivery tags are
// intentionally not used as durable positions because they are channel-local.
type Source struct {
	env            *rmq.Environment
	uri            string
	defaultStreams []string
}

// New returns an unconfigured RabbitMQ Streams source.
func New() *Source { return &Source{} }

// Validate checks the RabbitMQ source configuration.
func (*Source) Validate(cfg filament.Config) error {
	raw := cfg.String("uri")
	if raw == "" {
		return errors.New("rabbitmq: uri is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("rabbitmq: invalid uri: %w", err)
	}
	if u.Scheme != "rabbitmq-stream" && u.Scheme != "rabbitmq-stream+tls" {
		return fmt.Errorf("rabbitmq: unsupported uri scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("rabbitmq: uri must include a hostname")
	}
	if u.Fragment != "" {
		return errors.New("rabbitmq: uri must not include a fragment")
	}
	return nil
}

// Configure initializes the RabbitMQ source.
func (s *Source) Configure(ctx context.Context, cfg filament.Config) error {
	if s.env != nil {
		return errors.New("rabbitmq: already configured")
	}
	if err := s.Validate(cfg); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	env, err := rmq.NewEnvironment(rmq.NewEnvironmentOptions().SetUri(cfg.String("uri")))
	if err != nil {
		return err
	}
	s.env, s.uri = env, cfg.String("uri")
	s.defaultStreams = configStrings(cfg)
	return nil
}

// Extract reads records from the configured RabbitMQ source.
func (*Source) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return filament.ErrContinuousDisabled
}

// TestConnection opens a temporary RabbitMQ Streams environment and verifies the configured streams.
func (*Source) TestConnection(ctx context.Context, cfg filament.Config) (err error) {
	temp := New()
	if err := temp.Configure(ctx, cfg); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, temp.Teardown(ctx)) }()
	if len(temp.defaultStreams) == 0 {
		// streams are pipeline-scoped, so a connection test cannot require them.
		// This metadata round trip still proves the broker, credentials and vhost work.
		_, err = temp.env.StreamExists("filament-connection-test")
		return err
	}
	_, err = temp.Discover(ctx, filament.DiscoverOpts{})
	return err
}

// Teardown releases resources held by the RabbitMQ source.
func (s *Source) Teardown(context.Context) error {
	if s.env == nil {
		return nil
	}
	err := s.env.Close()
	s.env = nil
	return err
}

// Spec returns the RabbitMQ connector specification.
func (*Source) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{
		Name:           "rabbitmq",
		DisplayName:    "RabbitMQ",
		Description:    "Read RabbitMQ Streams continuously and replay from Filament-certified stream offsets after restart.",
		DarkLogoURL:    "https://cdn.getgalaxy.io/sources/source-icon-rabbitmq-dark.svg",
		LightLogoURL:   "https://cdn.getgalaxy.io/sources/source-icon-rabbitmq-light.svg",
		Version:        "1",
		Modes:          []filament.ReadMode{filament.ModeFull},
		SourcePolicies: filament.SourcePolicies(filament.IngestionFullAppend),
		Config: filament.ConfigSchema{Fields: []filament.ConfigField{
			{Name: "uri", Type: filament.FieldSecret, Secret: true, Required: true, Scope: filament.ScopeConnection, Help: "RabbitMQ Stream URI, for example rabbitmq-stream://user:password@host:5552/%2f"},
			{Name: "streams", Type: filament.FieldList, Scope: filament.ScopePipeline, Help: "RabbitMQ stream resources to consume"},
		}},
		Stream: &filament.StreamCapabilities{Input: filament.InputMessages, Ordering: []filament.Ordering{filament.OrderingNone}, Delivery: filament.DeliveryReplayableAtLeastOnce},
	}
}

func configStrings(cfg filament.Config) []string {
	raw := cfg.Raw()["streams"]
	switch v := raw.(type) {
	case []string:
		return slices.Clone(v)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

func messageBaseSchema(resource string) rowmodel.Schema {
	return rowmodel.Schema{Resource: resource, Fields: []rowmodel.Field{
		{Name: "stream", Logical: rowmodel.LogicalString},
		{Name: "offset", Logical: rowmodel.LogicalInt64},
	}}
}

var (
	_ filament.Source                   = (*Source)(nil)
	_ filament.StreamSource             = (*Source)(nil)
	_ filament.SchemaProvider           = (*Source)(nil)
	_ filament.Discoverable             = (*Source)(nil)
	_ filament.ReplicationStreamPlanner = (*Source)(nil)
	_ filament.LiveValidatable          = (*Source)(nil)
)
