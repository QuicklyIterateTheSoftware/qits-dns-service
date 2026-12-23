package resolve

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// However many names a source gives, one refresh ends in its budget, and the
// names that resolve are looked up first.
func TestARefreshIsBoundedAndKeepsWhatIsKnown(t *testing.T) {
	up := true
	a := &Addresses{Budget: 300 * time.Millisecond, Timeout: 100 * time.Millisecond, Parallel: 2,
		Lookup: func(ctx context.Context, name string) ([]netip.Addr, error) {
			if name == "good" && up {
				return []netip.Addr{netip.MustParseAddr("::ffff:10.0.0.9"), netip.MustParseAddr("fd00::1")}, nil
			}
			if name == "good" {
				return nil, errors.New("no such host")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
	a.Refresh(t.Context(), []string{"good"})
	names := []string{}
	for i := range 300 {
		names = append(names, fmt.Sprintf("bad%d", i))
	}
	names = append(names, "good")
	for range 2 {
		start := time.Now()
		a.Refresh(t.Context(), names)
		if took := time.Since(start); took > time.Second {
			t.Fatal(took)
		}
		if v, ok := a.First("good"); !ok || v != "10.0.0.9" {
			t.Fatal(v, ok)
		}
		up = false // then the lookup fails: the address stays
	}
	if _, ok := a.Get("bad0"); ok {
		t.Fatal("bad0")
	}
	a.Refresh(t.Context(), nil)
	if _, ok := a.Get("good"); ok {
		t.Fatal("a name nobody gives any more is still held")
	}
}
