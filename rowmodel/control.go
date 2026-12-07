package rowmodel

import "errors"

// ControlKind identifies a standalone source boundary marker.
type ControlKind uint8

// Control kinds distinguish source transactions, progress, and membership boundaries.
const (
	ControlUnspecified ControlKind = iota
	TxnBegin
	TxnEnd
	ProgressBoundary
	MemberActivated
	// KnownNewKeys marks the rest of the open transaction's rows for Resource
	// as keys the destination does not hold and the transaction has not
	// written before. A sink may land them as plain inserts. Landing names
	// them, and a replay of the same rows carries the same name. The
	// transaction must be the stream's only open one, here and for Truncate.
	KnownNewKeys
	// Truncate empties Resource's destination within the open transaction,
	// before any of its rows that follow.
	Truncate
)

// Control is a standalone source boundary, including boundaries with no rows.
// It supplies source evidence, not proof of pipeline completion or durability.
type Control struct {
	Kind               ControlKind
	Domain             DomainKey
	Position           Position
	TxnID              string
	Resource           string
	MembershipRevision int64
	// Landing identifies the rows a KnownNewKeys control marks.
	Landing string
}

// Clone returns a control with independently owned position bytes.
func (c Control) Clone() Control { c.Position = c.Position.Clone(); return c }

// Validate checks the control kind and its required source-boundary fields.
func (c Control) Validate() error {
	if err := c.Domain.Validate(); err != nil {
		return err
	}
	if err := c.Position.Validate(); err != nil {
		return err
	}
	switch c.Kind {
	case TxnBegin, TxnEnd:
		if c.TxnID == "" || c.Resource != "" || c.MembershipRevision != 0 {
			return errors.New("control: invalid transaction payload")
		}
	case ProgressBoundary:
		if c.TxnID != "" || c.Resource != "" || c.MembershipRevision != 0 {
			return errors.New("control: invalid progress payload")
		}
	case MemberActivated:
		if c.TxnID != "" || c.Resource == "" || c.MembershipRevision <= 0 {
			return errors.New("control: invalid membership payload")
		}
	case KnownNewKeys, Truncate:
		if c.TxnID != "" || c.Resource == "" || c.MembershipRevision != 0 || (c.Landing == "") == (c.Kind == KnownNewKeys) {
			return errors.New("control: invalid baseline payload")
		}
	default:
		return errors.New("control: unknown kind")
	}
	if c.Landing != "" && c.Kind != KnownNewKeys {
		return errors.New("control: landing outside a baseline mark")
	}
	return nil
}

// ResourceDomainRef describes a relationship, not an independently writable
// per-resource checkpoint. Multiple resources may share the same log domain.
type ResourceDomainRef struct {
	Resource string
	Domain   DomainKey
}
