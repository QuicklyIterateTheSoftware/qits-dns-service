package resolve

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
)

func TestUpstreamsComeFromResolvConfUnlessStated(t *testing.T) {
	conf := "# docker\nnameserver 127.0.0.11\noptions ndots:0\nnameserver ::1\n"
	if got := Upstreams(nil, conf); !slices.Equal(got, []string{"127.0.0.11:53", "[::1]:53"}) {
		t.Fatal(got)
	}
	if got := Upstreams([]string{"185.12.64.1", "dns.example:5353"}, conf); !slices.Equal(got, []string{"185.12.64.1:53", "dns.example:5353"}) {
		t.Fatal(got)
	}
}

func TestAVIPThatCannotBeResolvedKeepsItsLastValue(t *testing.T) {
	answer, fail := "10.231.0.9", false
	v := &VIPs{Lookup: func(context.Context, string) ([]netip.Addr, error) {
		if fail {
			return nil, errors.New("timeout")
		}
		return []netip.Addr{netip.MustParseAddr(answer)}, nil
	}}
	if !v.Refresh(context.Background(), []string{"dev-qits-mirror"}) {
		t.Fatal("the first value is a change")
	}
	fail = true
	v.Refresh(context.Background(), []string{"dev-qits-mirror"})
	if got, ok := v.Get("dev-qits-mirror"); !ok || got != "10.231.0.9" {
		t.Fatal(got, ok)
	}
	fail, answer = false, "10.231.0.10"
	if !v.Refresh(context.Background(), []string{"dev-qits-mirror"}) {
		t.Fatal("a moved VIP is a change")
	}
	if got, _ := v.Get("dev-qits-mirror"); got != "10.231.0.10" {
		t.Fatal(got)
	}
}
