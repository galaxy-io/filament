package manifest

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/webhooks"
)

// ModeWebhook marks a resource read from webhook deliveries rather than an
// API request. Its rows come from the bodies the provider sends, decoded with
// the resource's records path and projected with its fields, so a webhook
// resource and the API resource it mirrors share one schema.
const ModeWebhook = "webhook"

// IngestionField is the connection config field that chooses whether a
// connection reads the API, webhook deliveries or both. The source adds it
// when the manifest declares a webhook block next to API resources, and shows
// the manifest's own config fields only when the connection reads the API. A
// manifest with only webhook resources has no such choice and no field.
const IngestionField = "ingestion"

// WebhookSpec declares that the provider can push records to Filament. A
// connection receives them when its IngestionField includes webhooks.
type WebhookSpec struct {
	// Verify selects a profile that authenticates the sender's request.
	Verify WebhookVerifier `yaml:"verify,omitempty"`
	// Verifier is the legacy form with identity defined in the profile.
	Verifier    WebhookVerifier       `yaml:"verifier,omitempty"`
	DeliveryID  *WebhookValue         `yaml:"delivery_id,omitempty"`
	Deduplicate *WebhookDeduplication `yaml:"deduplicate,omitempty"`
	// Route, when set, accepts every delivery at the endpoint's single URL
	// and routes it to the webhook resource whose events name its type.
	Route *WebhookRoute `yaml:"route,omitempty"`
	// Setup is Markdown telling the user how to configure the sender, shown
	// alongside the delivery URL and signing secret. It may name delivery
	// URLs with SetupDeliveryURL placeholders, which the UI fills in.
	Setup string `yaml:"setup,omitempty"`
	// Secret says who creates the signing secret: "filament", the default,
	// or "provider" when the provider generates it and the user copies it
	// into the connection.
	Secret string `yaml:"secret,omitempty"`
}

// WebhookDeduplication names how the inbox recognizes a repeated delivery.
type WebhookDeduplication struct {
	By webhooks.Deduplication `yaml:"by"`
}

// Verification returns the profile declaration the manifest uses.
func (s WebhookSpec) Verification() WebhookVerifier {
	if s.Verify.Profile != "" {
		return s.Verify
	}
	return s.Verifier
}

// WebhookVerifier names a verifier profile and its parameters.
type WebhookVerifier struct {
	Profile string         `yaml:"profile"`
	Params  map[string]any `yaml:"params,omitempty"`
}

// WebhookValue names where a value is in a request. Exactly one is set.
type WebhookValue struct {
	Header string `yaml:"header,omitempty"`
	Body   string `yaml:"body,omitempty"`
}

func (v WebhookValue) source() webhooks.ValueSource {
	return webhooks.ValueSource{Header: v.Header, Body: v.Body}
}

// WebhookRoute names where a delivery's event type is. Each webhook
// resource lists the event types it reads in its events.
type WebhookRoute struct {
	Event WebhookValue `yaml:"event"`
}

// ParamsJSON returns the verifier parameters as a JSON object, nil when none.
func (v WebhookVerifier) ParamsJSON() (json.RawMessage, error) {
	if len(v.Params) == 0 {
		return nil, nil
	}
	return json.Marshal(v.Params)
}

// Ingress builds the receiver's routing configuration. The route maps every event type a webhook resource lists to that resource.
func (m *Manifest) Ingress() webhooks.Ingress {
	var out webhooks.Ingress
	if m.Webhook == nil {
		return out
	}
	if id := m.Webhook.DeliveryID; id != nil {
		source := id.source()
		out.DeliveryID = &source
	}
	if deduplication := m.Webhook.Deduplicate; deduplication != nil {
		out.Deduplicate = deduplication.By
	}
	if route := m.Webhook.Route; route != nil {
		events := map[string]string{}
		for _, r := range m.Resources {
			if r.IsWebhook() {
				for _, event := range r.Events {
					events[event] = r.Name
				}
			}
		}
		out.Route = &webhooks.Route{Event: route.Event.source(), Events: events}
	}
	return out
}

// IngressJSON is Ingress encoded for the connector spec, nil when empty.
func (m *Manifest) IngressJSON() json.RawMessage {
	ingress := m.Ingress()
	if ingress.IsZero() {
		return nil
	}
	raw, err := json.Marshal(ingress)
	if err != nil {
		return nil
	}
	return raw
}

// OnlyWebhooks reports whether every resource is read from webhook
// deliveries. Such a manifest makes no request, so it needs no base URL, and
// every connection of its source receives webhooks.
func (m *Manifest) OnlyWebhooks() bool {
	for _, r := range m.Resources {
		if !r.IsWebhook() {
			return false
		}
	}
	return len(m.Resources) > 0
}

// Values of FieldSpec.Delivery. A webhook resource's field reads what Filament
// recorded about the delivery instead of the body, for a value the provider
// sends only in a header or does not send at all. The names match the generic
// webhook source's columns.
const (
	// DeliveryID is Filament's own ID for the accepted delivery.
	DeliveryID = "id"
	// DeliveryProviderID is an identifier provided by the sender.
	DeliveryProviderID = "provider_id"
	// DeliveryReceivedAt is when the inbox accepted the delivery.
	DeliveryReceivedAt = "received_at"
)

// deliveryFieldTypes lists the column types each delivery value can take.
var deliveryFieldTypes = map[string][]string{
	DeliveryID:         {"string"},
	DeliveryProviderID: {"string"},
	DeliveryReceivedAt: {"timestamptz", "string"},
}

// validateFieldSources checks where a resource's fields read from. Only a
// webhook resource has a delivery, and it has no parent to read.
func validateFieldSources(agg *errs.ManifestErrors, at string, r *Resource) {
	for _, field := range r.Fields {
		fieldAt := fmt.Sprintf("%s.fields[%q]", at, field.Name)
		if r.IsWebhook() && readsParent(field) {
			_ = agg.Addf(fieldAt, "a webhook resource has no parent")
		}
		if field.Delivery == "" {
			continue
		}
		types, known := deliveryFieldTypes[field.Delivery]
		switch {
		case !r.IsWebhook():
			_ = agg.Addf(fieldAt+".delivery", "requires mode: webhook")
		case !known:
			_ = agg.Addf(fieldAt+".delivery", "unknown value %q: use id, provider_id or received_at", field.Delivery)
		case field.Path != "" || field.Value != nil || len(field.Tuple) > 0 || len(field.Shape) > 0 || field.MaxString != "" || field.Mode != "":
			_ = agg.Addf(fieldAt+".delivery", "cannot be combined with path, value, tuple, shape, max_string or mode")
		case field.Nullable:
			_ = agg.Addf(fieldAt+".nullable", "delivery values are always present")
		case !slices.Contains(types, field.Type):
			_ = agg.Addf(fieldAt+".type", "delivery %s must be %s", field.Delivery, strings.Join(types, " or "))
		}
	}
}

// readsParent reports whether a field's path, tuple or shape reads a parent
// capture. A tuple's literal: and query: entries read no path.
func readsParent(field FieldSpec) bool {
	if strings.HasPrefix(field.Path, "parent.") {
		return true
	}
	for _, path := range field.Tuple {
		if strings.HasPrefix(path, "parent.") {
			return true
		}
	}
	for _, path := range field.Shape {
		if strings.HasPrefix(path, "parent.") {
			return true
		}
	}
	return false
}

// IsWebhook reports whether the resource is read from webhook deliveries.
func (r Resource) IsWebhook() bool { return r.Mode == ModeWebhook }

// normalizeWebhookResource decodes a delivery body the way records decodes a
// response. No records path means the whole body is one record. Request
// defaults never apply: a webhook resource makes no request.
func normalizeWebhookResource(r *Resource) {
	switch r.Records {
	case "":
		r.Response.Root = DefaultResponseRoot
		r.Response.RecordsPath = ""
		if r.Response.Cardinality == "" {
			r.Response.Cardinality = "one"
		}
	case "$":
		r.Response.Root = "array"
		r.Response.RecordsPath = ""
	default:
		r.Response.Root = DefaultResponseRoot
		r.Response.RecordsPath = strings.TrimPrefix(r.Records, "$.")
	}
}

// webhookResourceShape keeps only what a webhook resource may declare. A
// webhook resource that differs from its shape declares a request setting.
// Listing what is allowed, rather than what is not, keeps a request field
// added to Resource later from passing silently.
func webhookResourceShape(r Resource) Resource {
	return Resource{
		Name: r.Name, Mode: r.Mode, Records: r.Records, Events: r.Events,
		PrimaryKey: r.PrimaryKey, Fields: r.Fields, FieldOverrides: r.FieldOverrides,
		UseFields: r.UseFields, ExcludeFields: r.ExcludeFields,
		Response: ResponseSpec{Root: r.Response.Root, RecordsPath: r.Response.RecordsPath, Cardinality: r.Response.Cardinality},
	}
}

// SetupDeliveryURL matches a delivery URL placeholder in setup text:
// {{delivery_url}} is the endpoint's single URL, which needs a route, and
// {{delivery_url:<resource>}} is one webhook resource's URL.
var SetupDeliveryURL = regexp.MustCompile(`\{\{\s*delivery_url(?::([^}\s]+))?\s*\}\}`)

// validateWebhook checks the webhook block and every webhook resource.
func validateWebhook(agg *errs.ManifestErrors, m *Manifest) {
	var webhookResources []string
	events := map[string]string{}
	for i := range m.Resources {
		r := &m.Resources[i]
		at := fmt.Sprintf("resources[%q]", r.Name)
		validateFieldSources(agg, at, r)
		if !r.IsWebhook() {
			if len(r.Events) > 0 {
				_ = agg.Addf(at+".events", "requires mode: webhook")
			}
			continue
		}
		webhookResources = append(webhookResources, r.Name)
		if m.Webhook == nil {
			_ = agg.Addf(at+".mode", "webhook resources require a top-level webhook block")
		}
		if !webhooks.ValidResourceName(r.Name) {
			_ = agg.Addf(at+".name", "webhook resource names may use only letters, digits, _ and -, up to 64 characters")
		}
		if !reflect.DeepEqual(webhookResourceShape(*r), *r) {
			_ = agg.Addf(at, "a webhook resource makes no request: declare only name, records, events, primary_key and fields")
		}
		if len(r.Events) > 0 && (m.Webhook == nil || m.Webhook.Route == nil) {
			_ = agg.Addf(at+".events", "requires webhook.route")
		}
		for _, event := range r.Events {
			if event == "" {
				_ = agg.Addf(at+".events", "may not list an empty event type")
				continue
			}
			if owner, ok := events[event]; ok {
				_ = agg.Addf(at+".events", "event %q is already routed to %q", event, owner)
				continue
			}
			events[event] = r.Name
		}
	}
	if m.Webhook == nil {
		return
	}
	if len(webhookResources) == 0 {
		_ = agg.Addf("webhook", "declares no resources with mode: webhook")
	}
	validateWebhookConfig(agg, m)
	if m.Webhook.Route != nil && len(events) == 0 {
		_ = agg.Addf("webhook.route", "no webhook resource lists events")
	}
	ingress := m.Ingress()
	// An empty route is reported above. Validate what remains.
	if ingress.Route != nil && len(ingress.Route.Events) == 0 {
		ingress.Route = nil
	}
	if err := validateWebhookVerification(m, ingress); err != nil {
		_ = agg.Addf("webhook", "%v", err)
	}
	validateProviderIDs(agg, m, ingress)
	for _, match := range SetupDeliveryURL.FindAllStringSubmatch(m.Webhook.Setup, -1) {
		switch resource := match[1]; {
		case resource == "" && m.Webhook.Route == nil:
			_ = agg.Addf("webhook.setup", "%s needs webhook.route; name a resource with {{delivery_url:<resource>}}", match[0])
		case resource != "" && !slices.Contains(webhookResources, resource):
			_ = agg.Addf("webhook.setup", "%s names %q, which is not a webhook resource", match[0], resource)
		}
	}
}

func validateProviderIDs(agg *errs.ManifestErrors, m *Manifest, ingress webhooks.Ingress) {
	if ingress.Deduplicate != webhooks.DeduplicateNone || ingress.DeliveryID != nil {
		return
	}
	switch m.Webhook.Verify.Profile {
	case webhooks.HMAC, webhooks.SharedSecretHeader:
		for _, r := range m.Resources {
			for _, field := range r.Fields {
				if field.Delivery == DeliveryProviderID {
					_ = agg.Addf(fmt.Sprintf("resources[%q].fields[%q].delivery", r.Name, field.Name),
						"provider_id requires a delivery ID source")
				}
			}
		}
	}
}

func validateWebhookVerification(m *Manifest, ingress webhooks.Ingress) error {
	v := m.Webhook.Verification()
	if m.Webhook.Verify.Profile != "" {
		if ingress.Deduplicate == "" {
			return fmt.Errorf("verify requires deduplicate.by")
		}
		if _, ok := v.Params["delivery_id"]; ok {
			return fmt.Errorf("declare delivery_id next to verify")
		}
	} else if m.Webhook.DeliveryID != nil || m.Webhook.Deduplicate != nil {
		return fmt.Errorf("delivery_id and deduplicate require verify")
	}
	params, err := v.ParamsJSON()
	if err != nil {
		return err
	}
	_, err = webhooks.BuildIngressVerifier(v.Profile, params, ingress)
	return err
}

// validateWebhookConfig checks the config of a manifest with a webhook block.
// The source adds the IngestionField and shows each connection field only to
// connections that read the API, which is the one condition a field can carry.
func validateWebhookConfig(agg *errs.ManifestErrors, m *Manifest) {
	if _, ok := m.Config[IngestionField]; ok {
		_ = agg.Addf("config."+IngestionField, "is reserved for the webhook block")
	}
	for name, spec := range m.Config {
		if spec.VisibleWhen != nil && spec.Scope != "pipeline" {
			_ = agg.Addf("config."+name+".visible_when", "is not supported with a webhook block")
		}
	}
}
