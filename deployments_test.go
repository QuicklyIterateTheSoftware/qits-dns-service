package main

import (
	"os"
	"strings"
	"testing"
)

// A recreate of qits-dns must not move the VIP other services were handed
// as their resolver (qits-3256, the one hazard): its deployment declares no
// volumes, no publishes, no aliases and no networks of its own, and keeps
// the resolver key.
func TestTheDeploymentKeepsTheVIPStable(t *testing.T) {
	raw, err := os.ReadFile(".config/qits/deployments.yml")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, " ") {
			continue
		}
		k, v, _ := strings.Cut(line, ":")
		keys[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	for _, k := range []string{"volumes", "publish", "publishes", "ports", "aliases", "networks", "network"} {
		if _, ok := keys[k]; ok {
			t.Errorf("deployments.yml declares %s", k)
		}
	}
	for k, want := range map[string]string{"dns_resolver": "true", "exposure": "private", "update_order": "start-first",
		"replicas": "2", "application": "qits-dns", "tls": "wildcard", "certificate_reload": "restart"} {
		if keys[k] != want {
			t.Errorf("deployments.yml %s is %q, want %q", k, keys[k], want)
		}
	}
}
