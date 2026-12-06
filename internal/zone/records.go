// Package zone keeps the platform's records in its public Hetzner zone: the
// plan of what the zone should hold, the pass that converges the owned RRSets
// on it, and the RRSet API client. It is the edge's HostRecords and
// HetznerAddressRecords, ported with their order (qits-3256 D7).
package zone

import (
	"context"
	"slices"
)

// OwnerLabel is the ownership label's key. Every RRSet this service creates
// carries it with Public or Private; nothing here writes or deletes an RRSet
// without it, so records a person made, and every TXT record, are never
// touched.
const OwnerLabel = "qits-exposure"

// The ownership label's values.
const (
	Public  = "public"
	Private = "private"
)

// TTL is what every owned RRSet carries: short, so a moved address is picked
// up quickly. Hetzner's floor.
const TTL = 60

// Types are the record types this service writes; Records.Owned lists these
// and nothing else.
var Types = []string{"A", "AAAA", "CNAME"}

// RRSet is one RRSet as the zone holds it. Name is relative to the zone, as
// Hetzner spells it ("@" for the apex).
type RRSet struct {
	Name   string
	Type   string
	TTL    int
	Labels map[string]string
	Values []string
}

// Owned reports whether the RRSet carries the ownership label with either
// value: the one test for ours.
func (r RRSet) Owned() bool {
	v := r.Labels[OwnerLabel]
	return v == Public || v == Private
}

// Exposure is the ownership label's value, "" on an RRSet that is not ours.
func (r RRSet) Exposure() string {
	if r.Owned() {
		return r.Labels[OwnerLabel]
	}
	return ""
}

// Records are the zone's address RRSets.
type Records interface {
	// Owned lists every A, AAAA and CNAME RRSet carrying the ownership label
	// with either value, every page.
	Owned(ctx context.Context) ([]RRSet, error)
	// Get returns the one RRSet of typ at name, nil when there is none.
	Get(ctx context.Context, name, typ string) (*RRSet, error)
	// Create creates name/typ with values, TTL and OwnerLabel=exposure.
	Create(ctx context.Context, name, typ string, values []string, exposure string) error
	// SetRecords replaces the records of name/typ.
	SetRecords(ctx context.Context, name, typ string, values []string) error
	// ChangeTTL sets name/typ's TTL to TTL.
	ChangeTTL(ctx context.Context, name, typ string) error
	// SetLabels replaces the labels of name/typ.
	SetLabels(ctx context.Context, name, typ string, labels map[string]string) error
	// Delete deletes name/typ; one already gone is no error.
	Delete(ctx context.Context, name, typ string) error
}

func isType(t string) bool { return slices.Contains(Types, t) }
