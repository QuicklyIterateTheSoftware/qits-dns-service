package config

import "testing"

func TestTheZoneModeIsShadowUnlessWriteIsStated(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "Wohlben.EU.")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ZoneMode != Shadow || c.Domain != "wohlben.eu" || c.TunnelAddress != "100.96.0.1" ||
		c.HetznerAPI != "http://dev-qits-egress:8081/hetzner/v1/" || c.OverlayListen != ":53" || c.TunnelListen != ":5300" {
		t.Fatalf("%+v", c)
	}
	t.Setenv("QITS_DNS_ZONE_MODE", "WRITE")
	if c, _ := Load(); c.ZoneMode != Write {
		t.Fatal(c.ZoneMode)
	}
	t.Setenv("QITS_DNS_ZONE_MODE", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown mode refuses to start")
	}
	t.Setenv("QITS_DNS_ZONE_MODE", "")
	t.Setenv("QITS_DNS_TUNNEL_ADDRESS", "fd00::1")
	if _, err := Load(); err == nil {
		t.Fatal("the tunnel address is IPv4")
	}
}
