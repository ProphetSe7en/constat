package main

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"time"

	"constat-ui/netsec"
)

// cgnatRange is 100.64.0.0/10, used by Tailscale and other overlay VPNs.
var cgnatRange = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// gotifyLANAddress reports whether ip is a local-network address a
// self-hosted Gotify server may live on: RFC1918, IPv6 ULA or CGNAT.
// Loopback and link-local (cloud metadata) are not included.
func gotifyLANAddress(ip net.IP) bool {
	return ip.IsPrivate() || cgnatRange.Contains(ip)
}

// gotifyHTTPClient returns the HTTP client for the Gotify server at rawURL.
//
// Gotify is usually self-hosted on the local network, which the shared
// notify client blocks as an SSRF guard. The admin sets this URL, so the
// local-network addresses its host resolves to are allowed for this one
// client. Every other private address, loopback and link-local stay
// blocked, and a public host simply uses the shared client.
func gotifyHTTPClient(rawURL string) *http.Client {
	allow := gotifyAllowlist(rawURL)
	if len(allow) == 0 {
		return sharedNotifyClient
	}
	return netsec.NewSafeHTTPClient(10*time.Second, allow)
}

func gotifyAllowlist(rawURL string) []net.IP {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	host := u.Hostname()
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		cancel()
		if err != nil {
			return nil
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	var allow []net.IP
	for _, ip := range ips {
		if gotifyLANAddress(ip) {
			allow = append(allow, ip)
		}
	}
	return allow
}
