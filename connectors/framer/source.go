// Package framer receives Framer form submissions through the webhook inbox.
// It is the generic webhook source with Framer's signing scheme and setup.
package framer

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/webhook"
	"github.com/galaxy-io/filament/webhooks"
	"github.com/galaxy-io/filament/webhooks/stream"
)

const setup = "In Framer, select the form on the canvas, click **Add…** next to **Send To** and choose **Webhook**. " +
	"Set the webhook URL to {{delivery_url}} followed by `/` and a resource name you add to the pipeline, " +
	"such as `/contact_form`. Framer accepts only `https://` URLs. " +
	"Paste this connection's signing key as the secret.\n\n" +
	"Run a pipeline that reads this source before the form goes live. " +
	"Until one has run, Filament answers `503`, and Framer drops a submission after five retries."

// Source reads Framer form submissions from the webhook inbox. Each form
// posts to its own resource.
type Source struct{ *webhook.Source }

// New returns a Framer source that attaches to the inbox the process supplies.
func New() *Source { return &Source{webhook.New()} }

// Spec describes the Framer source. Deliveries are verified with Framer's
// signing scheme and each resource is named on the endpoint.
func (s *Source) Spec() filament.ConnectorSpec {
	spec := s.Source.Spec()
	spec.Name = "framer"
	spec.DisplayName = "Framer"
	spec.Description = "Receive Framer form submissions through Filament's durable inbox."
	spec.DarkLogoURL = "https://cdn.getgalaxy.io/sources/source-icon-framer-dark.svg"
	spec.LightLogoURL = "https://cdn.getgalaxy.io/sources/source-icon-framer-light.svg"
	spec.Webhook = &filament.WebhookSpec{Verifier: webhooks.Framer, DynamicResources: true, Setup: setup}
	return spec
}

var (
	_ filament.Source                   = (*Source)(nil)
	_ filament.StreamSource             = (*Source)(nil)
	_ filament.MessageSchemaSource      = (*Source)(nil)
	_ filament.ReplicationStreamPlanner = (*Source)(nil)
	_ filament.SchemaProvider           = (*Source)(nil)
	_ filament.LiveValidatable          = (*Source)(nil)
	_ stream.InboxReader                = (*Source)(nil)
)
