package streamkit

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/galaxy-io/filament/rowmodel"
)

// BaselineCursor is one table's durable baseline progress in a continuous
// stream, the same for every source. A source stores it as its own position
// domain beside the log position, under a codec name it owns, with
// BaselineCursorCodec as the codec.
//
// A baseline lands as a sequence of epochs under an anchor, the point the
// table's log changes apply from. Anchoring again starts a new generation.
// Anchor and Token belong to the source, which alone reads them. Anchor names
// the point. Token says where the next epoch resumes.
type BaselineCursor struct {
	// Generation counts anchors, from 1. It orders anchors but does not name
	// one: an anchor that never certifies leaves its generation to the next.
	// Generation 0 is a planned baseline, one the stream owes but has not
	// anchored, with nothing else set.
	// Anything that must tell anchors apart, such as a landing name, uses the
	// anchor itself.
	Generation int `json:"generation"`
	// Seq counts the epochs landed in this generation. The first epoch of a
	// generation empties the destination.
	Seq    int             `json:"seq"`
	Anchor json.RawMessage `json:"anchor"`
	Token  json.RawMessage `json:"token,omitempty"`
	// Owed says the last epoch landed rows whose merge the next epoch owes.
	Owed bool `json:"owed,omitempty"`
	// Done says the table's baseline is complete under this generation.
	Done bool `json:"done,omitempty"`
}

// ErrInvalidBaselineCursor reports a malformed baseline cursor.
var ErrInvalidBaselineCursor = errors.New("streamkit: invalid baseline cursor")

// Truncates reports whether the next epoch is the generation's first, which
// empties the destination.
func (c BaselineCursor) Truncates() bool { return c.Seq == 0 }

// Position encodes the cursor under codec, canonically.
func (c BaselineCursor) Position(codec string) (rowmodel.Position, error) {
	if err := c.validate(); err != nil {
		return rowmodel.Position{}, err
	}
	// A planned cursor holds nothing, however its empty fields are spelled.
	if c.Planned() {
		c = BaselineCursor{}
	}
	compact := func(raw json.RawMessage) (json.RawMessage, error) {
		if len(raw) == 0 {
			return nil, nil
		}
		var b bytes.Buffer
		if err := json.Compact(&b, raw); err != nil {
			return nil, err
		}
		return b.Bytes(), nil
	}
	var err error
	if c.Anchor, err = compact(c.Anchor); err != nil {
		return rowmodel.Position{}, err
	}
	if c.Token, err = compact(c.Token); err != nil {
		return rowmodel.Position{}, err
	}
	value, err := json.Marshal(c)
	if err != nil {
		return rowmodel.Position{}, err
	}
	return rowmodel.Position{Codec: codec, Value: value}, nil
}

// ParseBaselineCursor decodes a cursor stored under codec.
func ParseBaselineCursor(codec string, p rowmodel.Position) (BaselineCursor, error) {
	var c BaselineCursor
	if p.Codec != codec || p.Version != 0 {
		return c, fmt.Errorf("%w: codec %s v%d", ErrInvalidBaselineCursor, p.Codec, p.Version)
	}
	if err := p.Validate(); err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(p.Value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%w: %w", ErrInvalidBaselineCursor, err)
	}
	return c, c.validate()
}

// Planned reports a baseline the stream owes and has not anchored yet.
func (c BaselineCursor) Planned() bool { return c.Generation == 0 }

func (c BaselineCursor) validate() error {
	progress := c.Seq != 0 || !absent(c.Anchor) || !absent(c.Token) || c.Owed || c.Done
	switch {
	case c.Planned() && progress:
		return fmt.Errorf("%w: a planned baseline has no progress", ErrInvalidBaselineCursor)
	case c.Planned():
		return nil
	case c.Generation < 1 || c.Seq < 0:
		return fmt.Errorf("%w: generation %d seq %d", ErrInvalidBaselineCursor, c.Generation, c.Seq)
	case len(c.Anchor) == 0 || !json.Valid(c.Anchor):
		return fmt.Errorf("%w: anchor", ErrInvalidBaselineCursor)
	case len(c.Token) > 0 && !json.Valid(c.Token):
		return fmt.Errorf("%w: token", ErrInvalidBaselineCursor)
	case c.Done && c.Owed:
		return fmt.Errorf("%w: done with a merge owed", ErrInvalidBaselineCursor)
	}
	return nil
}

// BaselineCursorCodec orders baseline cursors stored under its name: by
// generation, then by epochs landed. Two cursors of one generation under
// different anchors, or at one epoch with different contents, are
// incomparable. A source validates its own Anchor and Token when it reads them.
type BaselineCursorCodec struct {
	// Name is the codec name the cursors are stored under.
	Name string
}

// Validate checks the cursor's shape.
func (c BaselineCursorCodec) Validate(p rowmodel.Position) error {
	_, err := ParseBaselineCursor(c.Name, p)
	return err
}

// Canonicalize re-encodes the cursor in field order, with compact JSON.
func (c BaselineCursorCodec) Canonicalize(p rowmodel.Position) (rowmodel.Position, error) {
	cursor, err := ParseBaselineCursor(c.Name, p)
	if err != nil {
		return rowmodel.Position{}, err
	}
	return cursor.Position(c.Name)
}

// Compare orders two cursors.
func (c BaselineCursorCodec) Compare(a, b rowmodel.Position) (rowmodel.PositionOrder, error) {
	x, err := c.Canonicalize(a)
	if err != nil {
		return rowmodel.PositionIncomparable, err
	}
	y, err := c.Canonicalize(b)
	if err != nil {
		return rowmodel.PositionIncomparable, err
	}
	cx, _ := ParseBaselineCursor(c.Name, x)
	cy, _ := ParseBaselineCursor(c.Name, y)
	if cx.Generation == cy.Generation && !bytes.Equal(cx.Anchor, cy.Anchor) {
		return rowmodel.PositionIncomparable, nil
	}
	switch cmp.Or(cmp.Compare(cx.Generation, cy.Generation), cmp.Compare(cx.Seq, cy.Seq)) {
	case -1:
		return rowmodel.PositionBefore, nil
	case 1:
		return rowmodel.PositionAfter, nil
	}
	if !bytes.Equal(x.Value, y.Value) {
		return rowmodel.PositionIncomparable, nil
	}
	return rowmodel.PositionEqual, nil
}

// absent reports raw JSON that holds nothing.
func absent(raw json.RawMessage) bool {
	return len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null"
}
