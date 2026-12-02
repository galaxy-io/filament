package webhooks

import (
	"encoding/json"
	"fmt"
)

// Framer verifies Framer form webhooks. Framer signs the raw body followed
// directly by the Framer-Webhook-Submission-Id value with HMAC-SHA256 and
// sends "sha256=" and lowercase hex in Framer-Signature. The secret is used
// as is. That is the HMAC profile with fixed parameters.
//
// Framer sends no timestamp, so a delivery has no freshness check and a
// captured request keeps verifying. Replay protection rests on the
// submission ID alone. It is the provider delivery ID, so a replay of an
// accepted delivery resolves to the original receipt and is stored once
// while the inbox retains the original.
const Framer = "framer"

// minFramerKeyLength is the shortest secret Framer accepts.
const minFramerKeyLength = 32

const framerParams = `{
	"signature": {"header": "Framer-Signature", "prefix": "sha256="},
	"signed": "{body}{delivery_id}",
	"delivery_id": {"header": "Framer-Webhook-Submission-Id"}
}`

func init() {
	v, err := newHMAC(json.RawMessage(framerParams))
	if err != nil {
		panic("webhooks: framer: " + err.Error())
	}
	RegisterVerifier(Framer, framerVerifier{v.(hmacVerifier)})
}

// framerVerifier mints keys as the HMAC profile does and rejects imported
// keys Framer would refuse.
type framerVerifier struct{ hmacVerifier }

var _ KeyFormat = framerVerifier{}

func (v framerVerifier) ValidateKey(key string) error {
	if len(key) < minFramerKeyLength {
		return fmt.Errorf("a Framer signing secret must be at least %d characters", minFramerKeyLength)
	}
	return v.hmacVerifier.ValidateKey(key)
}
