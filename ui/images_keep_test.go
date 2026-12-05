package main

import (
	"testing"
	"time"
)

func TestMatchKeep(t *testing.T) {
	cases := []struct {
		pattern, tag string
		want         bool
	}{
		{"*:dev", "ghcr.io/me/app:dev", true},
		{"*:dev", "app:dev", true},
		{"*:dev", "app:latest", false},
		{"app:dev", "ghcr.io/me/app:dev", true},
		{"webapp", "webapp:v1", true},
		{"webapp", "ghcr.io/me/webapp:dev", true},
		{"webapp", "webapp-old:dev", false},
		{"webapp*", "webapp-old:dev", true},
		{"ghcr.io/me/*", "ghcr.io/me/app:1.2", true},
		{"ghcr.io/me/*", "docker.io/me/app:1.2", false},
		{"localhost:5000/app", "localhost:5000/app:dev", true},
		{"APP:DEV", "app:dev", true},
		{"*:rescued-*", "myapp:rescued-1", true},
		{"app:v?", "app:v1", true},
		{"app:v?", "app:v10", false},
	}
	for _, c := range cases {
		if got := matchKeep(c.pattern, c.tag); got != c.want {
			t.Errorf("matchKeep(%q, %q) = %v, want %v", c.pattern, c.tag, got, c.want)
		}
	}
}

func TestKeepReason(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	r := cleanupRules{now: now, minAge: 3 * 24 * time.Hour, patterns: keepPatterns("*:dev, myapp:*")}
	old := now.Add(-10 * 24 * time.Hour).Unix()
	pulled := []string{"ghcr.io/me/app@sha256:abc"}
	cases := []struct {
		name    string
		tags    []string
		digests []string
		labels  map[string]string
		created int64
		want    string
	}{
		{"keep list", []string{"ghcr.io/me/app:dev"}, pulled, nil, old, "on the keep list (*:dev)"},
		{"second pattern", []string{"myapp:latest"}, pulled, nil, old, "on the keep list (myapp:*)"},
		{"label", []string{"app:1"}, pulled, map[string]string{"constat.keep": "true"}, old, "label constat.keep=true"},
		{"local build", []string{"app:1"}, nil, nil, old, "built on this server, cannot be pulled again"},
		{"too new", []string{"app:1"}, pulled, nil, now.Add(-24 * time.Hour).Unix(), "newer than 3 days"},
		{"removable", []string{"app:1"}, pulled, nil, old, ""},
	}
	for _, c := range cases {
		if got := r.keepReason(c.tags, c.digests, c.labels, c.created); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	r.minAge = 0
	if got := r.keepReason([]string{"app:1"}, pulled, nil, now.Unix()); got != "" {
		t.Errorf("min age 0 should not keep, got %q", got)
	}
	if got := (cleanupRules{now: now, minAge: 24 * time.Hour}).keepReason([]string{"a:1"}, pulled, nil, now.Unix()); got != "newer than 1 day" {
		t.Errorf("singular: %q", got)
	}
}

func TestCleanupKeepValidation(t *testing.T) {
	for _, ok := range []string{"", "*:dev webapp:*", "ghcr.io/me/app:dev,myapp:*", "localhost:5000/a@b"} {
		if !validKeepPatterns.MatchString(ok) {
			t.Errorf("should accept %q", ok)
		}
	}
	for _, bad := range []string{`a"b`, "a;rm", "$(x)", "a\\b"} {
		if validKeepPatterns.MatchString(bad) {
			t.Errorf("should refuse %q", bad)
		}
	}
}
