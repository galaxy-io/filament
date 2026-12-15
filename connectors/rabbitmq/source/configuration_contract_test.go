package source

import (
	"context"
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestConfigurationContractURI(t *testing.T) {
	cases := []struct {
		name    string
		uri     string
		wantErr bool
	}{
		{"valid stream", "rabbitmq-stream://localhost:5552", false},
		{"valid TLS", "rabbitmq-stream+tls://localhost:5551", false},
		{"valid vhost", "rabbitmq-stream://localhost:5552/%2f", false},
		{"missing URI", "", true},
		{"unsupported scheme", "https://localhost", true},
		{"classic AMQP", "amqp://localhost", true},
		{"missing hostname", "rabbitmq-stream:///path", true},
		{"fragment", "rabbitmq-stream://localhost#fragment", true},
		{"malformed URI", "rabbitmq-stream://%zz", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := filament.NewConfig(map[string]any{
				"uri": tc.uri,
			})

			err := New().Validate(cfg)

			if (err != nil) != tc.wantErr {
				t.Fatalf("validation result: %v; want error: %v",
					err, tc.wantErr)
			}
		})
	}
}

func TestConfigurationContractStreams(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want []string
	}{
		{
			"typed slice",
			[]string{"orders", "customers"},
			[]string{"orders", "customers"},
		},
		{
			"generic slice",
			[]any{"orders", "customers"},
			[]string{"orders", "customers"},
		},
		{
			"mixed slice",
			[]any{"orders", 42, nil, "customers"},
			[]string{"orders", "customers"},
		},
		{"unsupported value", 42, nil},
		{"missing value", nil, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := filament.NewConfig(map[string]any{
				"streams": tc.raw,
			})

			got := configStrings(cfg)

			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestConfigurationContractIndependentSlice(t *testing.T) {
	original := []string{"orders", "customers"}

	cfg := filament.NewConfig(map[string]any{
		"streams": original,
	})

	got := configStrings(cfg)
	got[0] = "changed"

	if original[0] != "orders" {
		t.Fatal("configuration input was mutated")
	}
}

func TestConfigurationContractCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	src := New()

	cfg := filament.NewConfig(map[string]any{
		"uri": "rabbitmq-stream://localhost:5552",
	})

	if err := src.Configure(ctx, cfg); err == nil {
		t.Fatal("canceled configuration accepted")
	}

	if src.env != nil {
		t.Fatal("environment created with canceled context")
	}
}

func TestConfigurationContractInvalidSetup(t *testing.T) {
	src := New()

	cfg := filament.NewConfig(map[string]any{
		"uri": "",
	})

	if err := src.Configure(context.Background(), cfg); err == nil {
		t.Fatal("invalid configuration accepted")
	}

	if src.env != nil {
		t.Fatal("invalid configuration created an environment")
	}
}

func TestConfigurationContractEmptyTeardown(t *testing.T) {
	src := New()

	for i := 0; i < 2; i++ {
		if err := src.Teardown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}
