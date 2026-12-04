package tools

import (
	"context"
	"net"
	"testing"
)

func TestBrowserLandingChecksReportedURL(t *testing.T) {
	ctx := context.Background()
	if err := checkBrowserLocation(ctx, "https://192.0.2.1/"); err != nil {
		t.Fatalf("public page denied: %v", err)
	}
	if err := checkBrowserLocation(ctx, "http://127.0.0.1/"); err == nil {
		t.Fatal("browser reported a loopback landing URL, but it was not denied")
	}
}

func TestBrowserLandingAllowsInternalErrorPage(t *testing.T) {
	for _, rawURL := range []string{"about:blank", "chrome-error://chromewebdata/"} {
		if err := checkBrowserLocation(t.Context(), rawURL); err != nil {
			t.Errorf("landing on %s: %v", rawURL, err)
		}
		if err := checkBrowserURL(t.Context(), rawURL, nil); err == nil {
			t.Errorf("direct navigation to %s was allowed", rawURL)
		}
	}
}

func TestNetworkTargetDenials(t *testing.T) {
	for _, host := range []string{
		"2130706433", "127.1", "127.0.1", "0x7f000001", "0x7F.1", "017700000001", "0177.0.0.1", "127.0.00.1",
		"127.0.0.1.", "0", "127。0。0。1", "１２７.０.０.１",
		"[::]", "[::ffff:127.0.0.1]", "100.64.0.1", "100.100.100.100", "100.127.255.255", "[64:ff9b::7f00:1]",
		"localhost.", "subdomain.localhost", "no-such-host.invalid.",
	} {
		t.Run(host, func(t *testing.T) {
			target := "http://" + host + "/"
			if err := validateBrowserURL(target, false); err == nil {
				t.Error("browser allowed target")
			}
			if err := validateURL(target); err == nil {
				t.Error("web_fetch allowed target")
			}
			for _, policy := range []*CapabilityPolicy{nil, {Network: true}} {
				if denial := CheckNetworkTarget("browser", target, policy); denial == nil {
					t.Error("network policy allowed target")
				}
			}
		})
	}
}

func TestNonPublicIPRanges(t *testing.T) {
	for _, tt := range []struct {
		ip      string
		private bool
	}{
		{"::", true},
		{"100.63.255.255", false},
		{"100.64.0.0", true},
		{"100.64.0.1", true},
		{"100.100.100.100", true},
		{"100.127.255.255", true},
		{"100.128.0.0", false},
		{"::ffff:100.64.0.1", true},
		{"64:ff9b::7f00:1", true},
	} {
		if got := isPrivateIP(net.ParseIP(tt.ip)); got != tt.private {
			t.Errorf("isPrivateIP(%q) = %t, want %t", tt.ip, got, tt.private)
		}
	}
}
