package tools

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
)

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("64:ff9b::/96"),
}

func isPrivateAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func isPrivateIP(ip net.IP) bool {
	addr, _ := netip.AddrFromSlice(ip)
	return isPrivateAddr(addr)
}

func httpTargetHost(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("only http/https URLs are supported")
	}
	host := parsed.Hostname()
	if strings.HasPrefix(parsed.Host, "[") != strings.Contains(host, ":") {
		return "", fmt.Errorf("invalid URL hostname %q", host)
	}
	return strictNetworkHost(host)
}

func strictNetworkHost(host string) (string, error) {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		return addr.String(), nil
	}
	ascii, err := idna.Lookup.ToASCII(host)
	name := strings.TrimSuffix(strings.ToLower(ascii), ".")
	labels := strings.Split(name, ".")
	if err != nil || len(name) > 253 || numericHostLabel(labels[len(labels)-1]) {
		return "", fmt.Errorf("invalid or ambiguous hostname %q", host)
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || strings.ContainsFunc(label, func(char rune) bool {
			return !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-')
		}) {
			return "", fmt.Errorf("invalid hostname %q", host)
		}
	}
	return strings.ToLower(ascii), nil
}

// numericHostLabel implements the browser's "ends in a number" test for the
// final label. Only strict IPv4 literals may reach this point as addresses.
func numericHostLabel(label string) bool {
	if hex, ok := strings.CutPrefix(label, "0x"); ok {
		return strings.Trim(hex, "0123456789abcdef") == ""
	}
	return label != "" && strings.Trim(label, "0123456789") == ""
}

func isLoopbackTarget(host string) bool {
	addr, _ := netip.ParseAddr(host)
	return host == "localhost" || addr.Unmap().IsLoopback()
}

// publicTargetAddrs checks all answers before allowing any connection. HTTP
// dials use the returned IPs directly, without another DNS lookup.
func publicTargetAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	name := strings.TrimSuffix(host, ".")
	if name == "localhost" || strings.HasSuffix(name, ".localhost") || strings.HasSuffix(name, ".internal") || strings.HasSuffix(name, ".local") {
		return nil, fmt.Errorf("requests to local hosts such as localhost are not allowed: %q", host)
	}
	addr, err := netip.ParseAddr(host)
	addrs := []netip.Addr{addr}
	if err != nil {
		addrs, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve hostname %q: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("hostname %q resolved to no addresses", host)
		}
	}
	for _, addr := range addrs {
		if isPrivateAddr(addr) {
			return nil, fmt.Errorf("requests to private IP addresses are not allowed: %s", addr)
		}
	}
	return addrs, nil
}
