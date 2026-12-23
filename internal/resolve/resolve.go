// Package resolve reads what the answers need from the container's own
// resolver: the service VIPs, through Docker's embedded DNS, and the
// upstreams the tunnel view forwards to.
package resolve

import (
	"bufio"
	"net"
	"net/netip"
	"os"
	"strings"
)

// Upstreams are the tunnel view's resolvers as host:port: stated when given,
// else the nameserver lines of resolvConf (in a container, Docker's embedded
// resolver, which forwards to the host's).
func Upstreams(stated []string, resolvConf string) []string {
	var out []string
	add := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}
		if a, err := netip.ParseAddr(entry); err == nil {
			out = append(out, net.JoinHostPort(a.String(), "53"))
			return
		}
		if _, _, err := net.SplitHostPort(entry); err == nil {
			out = append(out, entry)
			return
		}
		out = append(out, net.JoinHostPort(entry, "53"))
	}
	if len(stated) > 0 {
		for _, s := range stated {
			add(s)
		}
		return out
	}
	sc := bufio.NewScanner(strings.NewReader(resolvConf))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			add(fields[1])
		}
	}
	return out
}

// ResolvConf is /etc/resolv.conf, "" when it cannot be read.
func ResolvConf() string {
	raw, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return ""
	}
	return string(raw)
}
