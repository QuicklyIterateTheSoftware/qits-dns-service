package resolve

import (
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
