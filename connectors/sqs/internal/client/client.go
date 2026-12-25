// Package client holds AWS SQS connection settings, validation, and client construction.
package client

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/galaxy-io/filament"
)

// Catalog identity shared by the connector.
const (
	DisplayName  = "Amazon SQS"
	DarkLogoURL  = "https://cdn.getgalaxy.io/sources/source-icon-sqs-dark.svg"
	LightLogoURL = "https://cdn.getgalaxy.io/sources/source-icon-sqs-light.svg"

	AuthMethodInstanceProfile = "instance_profile"
	AuthMethodIAMCredentials  = "iam_credentials"
)

// Settings holds validated AWS SQS connection settings.
type Settings struct {
	Region          string
	Endpoint        string
	AuthMethod      string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// Fields returns the connection-scoped configuration for Amazon SQS.
func Fields() []filament.ConfigField {
	iamCredentials := &filament.FieldCondition{Field: "auth_method", Values: []string{AuthMethodIAMCredentials}}
	return []filament.ConfigField{
		{Name: "region", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "AWS region hosting the target SQS queue (e.g. us-east-1)."},
		{Name: "endpoint", Type: filament.FieldString, Scope: filament.ScopeConnection, Help: "Custom SQS endpoint URL for LocalStack or AWS VPC endpoints; defaults to AWS."},
		{Name: "auth_method", Type: filament.FieldEnum, Default: AuthMethodInstanceProfile, Scope: filament.ScopeConnection, Help: "How Filament authenticates to AWS SQS.", Enum: []filament.EnumOption{
			{Value: AuthMethodInstanceProfile, Label: "Instance Profile"},
			{Value: AuthMethodIAMCredentials, Label: "IAM Credentials"},
		}},
		{Name: "access_key_id", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "AWS access key ID."},
		{Name: "secret_access_key", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "AWS secret access key."},
		{Name: "session_token", Type: filament.FieldSecret, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "Optional AWS session token for temporary credentials."},
	}
}

// Resolve validates and extracts connection-scoped AWS SQS settings.
func Resolve(cfg filament.Config) (Settings, error) {
	s := Settings{
		Region:          strings.TrimSpace(cfg.String("region")),
		Endpoint:        strings.TrimSpace(cfg.String("endpoint")),
		AuthMethod:      strings.TrimSpace(cfg.String("auth_method")),
		AccessKeyID:     cfg.Secret("access_key_id"),
		SecretAccessKey: cfg.Secret("secret_access_key"),
		SessionToken:    cfg.Secret("session_token"),
	}
	if s.Region == "" {
		return Settings{}, errors.New("sqs: region is required")
	}
	if s.AuthMethod == "" {
		s.AuthMethod = AuthMethodInstanceProfile
	}
	credentialsPresent := s.AccessKeyID != "" || s.SecretAccessKey != "" || s.SessionToken != ""
	switch s.AuthMethod {
	case AuthMethodInstanceProfile:
		if credentialsPresent {
			return Settings{}, fmt.Errorf("sqs: IAM credential fields require auth_method %q", AuthMethodIAMCredentials)
		}
	case AuthMethodIAMCredentials:
		if s.AccessKeyID == "" || s.SecretAccessKey == "" {
			return Settings{}, fmt.Errorf("sqs: access_key_id and secret_access_key are required for auth_method %q", AuthMethodIAMCredentials)
		}
	default:
		return Settings{}, fmt.Errorf("sqs: unsupported auth_method %q", s.AuthMethod)
	}
	return s, nil
}

// Validate checks connection settings independently of pipeline settings.
func Validate(cfg filament.Config) error {
	_, err := Resolve(cfg)
	return err
}

// New constructs an AWS SQS client from validated connection settings.
func New(ctx context.Context, cfg filament.Config) (*sqs.Client, error) {
	s, err := Resolve(cfg)
	if err != nil {
		return nil, err
	}
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(s.Region),
	}
	if s.AuthMethod == AuthMethodIAMCredentials {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(s.AccessKeyID, s.SecretAccessKey, s.SessionToken),
		))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("sqs: load AWS config: %w", err)
	}
	var sqsOpts []func(*sqs.Options)
	if s.Endpoint != "" {
		sqsOpts = append(sqsOpts, func(o *sqs.Options) {
			o.BaseEndpoint = aws.String(s.Endpoint)
		})
	}
	return sqs.NewFromConfig(awsCfg, sqsOpts...), nil
}
