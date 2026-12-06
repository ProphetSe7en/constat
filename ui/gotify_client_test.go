package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGotifyAllowlist(t *testing.T) {
	cases := map[string]int{
		"http://192.168.1.20:8080": 1,
		"http://10.0.0.5":          1,
		"http://100.101.102.103":   1, // Tailscale
		"http://[fd00::1]:80":      1,
		"http://127.0.0.1:80":      0,
		"http://169.254.169.254":   0, // cloud metadata
		"https://8.8.8.8":          0, // public: shared client
		"not a url":                0,
		"http://localhost:80":      0,
	}
	for u, want := range cases {
		if got := len(gotifyAllowlist(u)); got != want {
			t.Errorf("%s: %d allowed IPs, want %d", u, got, want)
		}
	}
	if gotifyHTTPClient("https://8.8.8.8") != sharedNotifyClient {
		t.Error("a public host should use the shared client")
	}
}

// Loopback stays blocked for the Gotify client too, like for the shared
// notify client.
func TestGotifyClientKeepsLoopbackBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	if gotifyLANAddress(net.ParseIP("127.0.0.1")) {
		t.Fatal("loopback must not count as a LAN address")
	}
	if _, err := gotifyHTTPClient(srv.URL).Get(srv.URL); err == nil {
		t.Fatal("gotify client should block loopback")
	}
}
