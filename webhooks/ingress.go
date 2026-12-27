package webhooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Ingress tells the receiver how to handle a delivery beyond verifying it.
// It carries delivery identity, deduplication and routing. Saving an endpoint
// copies these settings from the connector spec into one stored JSON object.
type Ingress struct {
	Route       *Route        `json:"route,omitempty"`
	DeliveryID  *ValueSource  `json:"delivery_id,omitempty"`
	Deduplicate Deduplication `json:"deduplicate,omitempty"`
}

// Deduplication controls how the inbox recognizes repeated deliveries. Empty
// preserves the delivery ID returned by a legacy verifier.
type Deduplication string

// Deduplication modes: by the delivery ID, or not at all.
const (
	// DeduplicateDeliveryID recognizes a retry by the sender's delivery ID.
	DeduplicateDeliveryID Deduplication = "delivery_id"
	// DeduplicateNone stores every accepted request as its own delivery.
	DeduplicateNone Deduplication = "none"
	// DeduplicateBody identifies a delivery by its resource and the SHA-256
	// of its body, for a sender that has no delivery ID but resends the same
	// bytes. An identical body sent again while the inbox retains the
	// original is the same delivery, and a changed body is a new one.
	DeduplicateBody Deduplication = "body"
)

// BodyDeliveryID is the delivery ID DeduplicateBody gives a request. The
// resource is part of it because the inbox deduplicates per endpoint, so the
// same body sent to two resources stays two deliveries.
func BodyDeliveryID(resource string, body []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(resource))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// RouteAny maps every event type that has no resource of its own.
const RouteAny = "*"

// Route finds the resource of a delivery sent to the endpoint's single URL,
// for providers that send every event type to one URL and name the type in
// a header or the body. Events maps each event type to the resource that
// reads it. RouteAny catches the rest. A delivery whose type maps to nothing
// is acknowledged and dropped, so the sender does not retry it.
type Route struct {
	Event  ValueSource       `json:"event"`
	Events map[string]string `json:"events"`
}

// Resolve returns the resource that reads a delivery.
func (r *Route) Resolve(header http.Header, body []byte) (string, bool) {
	event, ok := r.Event.lookup(header, body)
	if !ok {
		return "", false
	}
	if resource, ok := r.Events[event]; ok {
		return resource, true
	}
	resource, ok := r.Events[RouteAny]
	return resource, ok
}

func (r *Route) validate() error {
	if err := r.Event.validate("route event"); err != nil {
		return err
	}
	if len(r.Events) == 0 {
		return errors.New("route maps no events")
	}
	for event, resource := range r.Events {
		if event == "" {
			return errors.New("route maps an empty event type")
		}
		if !ValidResourceName(resource) {
			return fmt.Errorf("route maps event %q to invalid resource %q", event, resource)
		}
	}
	return nil
}

// Validate checks the ingress configuration.
func (i Ingress) Validate() error {
	switch i.Deduplicate {
	case "":
		if i.DeliveryID != nil {
			return errors.New("delivery_id requires a deduplication policy")
		}
	case DeduplicateDeliveryID, DeduplicateNone:
	case DeduplicateBody:
		if i.DeliveryID != nil {
			return errors.New("deduplicating by body takes no delivery_id: the body identifies the delivery")
		}
	default:
		return fmt.Errorf("unknown deduplication policy %q", i.Deduplicate)
	}
	if i.DeliveryID != nil {
		if err := i.DeliveryID.validate("delivery_id"); err != nil {
			return err
		}
	}
	if i.Route != nil {
		return i.Route.validate()
	}
	return nil
}

// IsZero reports whether the ingress configures nothing.
func (i Ingress) IsZero() bool {
	return i.Route == nil && i.DeliveryID == nil && i.Deduplicate == ""
}

// ParseIngress decodes stored ingress configuration. Empty input is none.
func ParseIngress(raw []byte) (Ingress, error) {
	var out Ingress
	if emptyParams(raw) {
		return out, nil
	}
	// Stored rows decode leniently: a server rolled back past a newer
	// ingress field still loads the endpoint and ignores the field.
	if err := json.Unmarshal(raw, &out); err != nil {
		return Ingress{}, fmt.Errorf("webhook ingress: %w", err)
	}
	if out.Route != nil {
		out.Route.Event = out.Route.Event.canonical()
	}
	return out, out.Validate()
}

// StoredIngress encodes ingress configuration as the store keeps it: a JSON
// object, "{}" when there is none.
func StoredIngress(i Ingress) []byte {
	if i.IsZero() {
		return []byte("{}")
	}
	raw, err := json.Marshal(i)
	if err != nil {
		return []byte("{}")
	}
	return raw
}
