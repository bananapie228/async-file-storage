package temporal

import (
	"errors"
	"net"
	"testing"
)

// The dial guard is checked directly here: a test cannot stand up a public first hop that
// redirects inside, and every connection (redirects included) goes through this rule.
func TestRefuseNonPublic(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.65.254", // loopback, private (Docker networks)
		"169.254.169.254", "100.100.100.200", "0.0.0.0", "224.0.0.1", // metadata, CGNAT, unspecified, multicast
		"::1", "fd00::1", "fe80::1", "::ffff:127.0.0.1", "::", // IPv6 loopback, ULA, link-local, mapped v4
	}
	allowed := []string{"93.184.215.14", "8.8.8.8", "2606:2800:21f:cb07:6820:80da:af6b:8b2c"}

	for _, ip := range blocked {
		if err := refuseNonPublic("tcp", net.JoinHostPort(ip, "80"), nil); !errors.Is(err, errBlockedAddress) {
			t.Errorf("%s: got %v, want blocked", ip, err)
		}
	}
	for _, ip := range allowed {
		if err := refuseNonPublic("tcp", net.JoinHostPort(ip, "443"), nil); err != nil {
			t.Errorf("%s: got %v, want allowed", ip, err)
		}
	}
}
