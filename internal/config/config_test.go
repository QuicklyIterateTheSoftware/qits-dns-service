package config

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
)

func TestTheZoneModeIsShadowUnlessWriteIsStated(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "Wohlben.EU.")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ZoneMode != apigen.ShadowZoneModeShadow || c.Domain != "wohlben.eu" ||
		c.HetznerAPI != "http://dev-qits-egress-goservice:8081/hetzner/v1/" || c.OverlayListen != ":53" || c.TunnelListen != ":5300" {
		t.Fatalf("%+v", c)
	}
	t.Setenv("QITS_DNS_ZONE_MODE", "WRITE")
	if c, _ := Load(); c.ZoneMode != apigen.ShadowZoneModeWrite {
		t.Fatal(c.ZoneMode)
	}
	t.Setenv("QITS_DNS_ZONE_MODE", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown mode refuses to start")
	}
}

// Direct ingress (qits-3260): on by default, each part a setting; a value
// that is not a boolean refuses to start.
func TestTheIngressSettings(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "wohlben.eu")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.TLSAddr != ":443" || c.Ingress != (Ingress{TLS: true, Gate: true, CORS: true}) {
		t.Fatalf("%+v", c)
	}
	t.Setenv("QITS_HTTPS_ADDR", ":9443")
	for _, k := range []string{"QITS_INGRESS_TLS_ENABLED", "QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED"} {
		t.Setenv(k, "false")
	}
	if c, err := Load(); err != nil || c.TLSAddr != ":9443" || c.Ingress != (Ingress{}) {
		t.Fatalf("%+v %v", c, err)
	}
	for _, k := range []string{"QITS_INGRESS_TLS_ENABLED", "QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED"} {
		t.Setenv(k, "off-ish")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), k) {
			t.Fatalf("%s: %v", k, err)
		}
		t.Setenv(k, "")
	}
}

// The node address is qits-dns' own setting, QITS_DNS_NODE_ADDRESS
// (qits-3261). The old name, QITS_EDGE_DNS_NODE_ADDRESS, is read for one
// release when the new one is empty, so the code can ship before the
// setting moves.
func TestTheNodeAddressIsQitsDNSOwnSetting(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "wohlben.eu")
	t.Setenv("QITS_EDGE_DNS_NODE_ADDRESS", "")
	t.Setenv("QITS_DNS_NODE_ADDRESS", "46.224.171.33, 2a01:4f8::1")
	c, err := Load()
	if err != nil || strings.Join(c.NodeAddress, " ") != "46.224.171.33 2a01:4f8::1" || c.NodeAddressSetting != "QITS_DNS_NODE_ADDRESS" {
		t.Fatalf("%v %q %q", err, c.NodeAddress, c.NodeAddressSetting)
	}
	t.Setenv("QITS_EDGE_DNS_NODE_ADDRESS", "192.0.2.1")
	if c, _ := Load(); strings.Join(c.NodeAddress, " ") != "46.224.171.33 2a01:4f8::1" {
		t.Fatalf("the new name wins: %q", c.NodeAddress)
	}
	t.Setenv("QITS_DNS_NODE_ADDRESS", " ")
	if c, _ := Load(); strings.Join(c.NodeAddress, " ") != "192.0.2.1" || c.NodeAddressSetting != "QITS_EDGE_DNS_NODE_ADDRESS" {
		t.Fatalf("the old name is the fallback: %q %q", c.NodeAddress, c.NodeAddressSetting)
	}
	t.Setenv("QITS_EDGE_DNS_NODE_ADDRESS", "")
	if c, _ := Load(); len(c.NodeAddress) != 0 || c.NodeAddressSetting != "" {
		t.Fatalf("neither: %q %q", c.NodeAddress, c.NodeAddressSetting)
	}
}

func TestNodesControlURLDefaultsAndOverrides(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "Wohlben.EU.")
	t.Setenv("QITS_ENVIRONMENT", "prod")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.NodesControlURL != "https://nodes.wohlben.eu" || c.NodesControlAlias != "prod-nodes-control:443" {
		t.Fatalf("default: %q %q", c.NodesControlURL, c.NodesControlAlias)
	}
	t.Setenv("QITS_DNS_NODES_CONTROL_URL", "http://127.0.0.1:9090/")
	if c, err := Load(); err != nil || c.NodesControlURL != "http://127.0.0.1:9090" || c.NodesControlAlias != "" {
		t.Fatalf("explicit: %q %q %v", c.NodesControlURL, c.NodesControlAlias, err)
	}
	t.Setenv("QITS_DNS_NODES_CONTROL_URL", " ")
	if c, err := Load(); err != nil || c.NodesControlURL != "" || c.NodesControlAlias != "" {
		t.Fatalf("disabled: %q %q %v", c.NodesControlURL, c.NodesControlAlias, err)
	}
}
