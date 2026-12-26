package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestUnraidImageKey(t *testing.T) {
	for ref, want := range map[string]string{
		"adminer": "library/adminer:latest", "redis:7": "library/redis:7",
		"binhex/arch-krusader": "binhex/arch-krusader:latest", "ghcr.io/me/app:dev": "ghcr.io/me/app:dev",
		"localhost:5000/app": "localhost:5000/app:latest",
	} {
		if got := unraidImageKey(ref); got != want {
			t.Errorf("%s = %q, want %q", ref, got, want)
		}
	}
}

func TestNoteForUnraid(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.json")
	if noteForUnraid(p, "app", "sha256:new") == nil {
		t.Error("a missing file must be reported")
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("the file must not be created")
	}
	if noteForUnraid(dir, "app", "sha256:new") == nil {
		t.Error("a folder must be reported")
	}

	write := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	type entry struct{ Local, Remote, Status string }
	read := func() map[string]entry {
		raw, _ := os.ReadFile(p)
		out := map[string]entry{}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		return out
	}
	other := entry{"sha256:a", "sha256:b", "false"}
	write(`{"library/app:latest":{"local":"sha256:old","remote":"sha256:new","status":"false"},
		"me/other:latest":{"local":"sha256:a","remote":"sha256:b","status":"false"}` + "\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n}")
	before, _ := os.Stat(p)
	if err := noteForUnraid(p, "app", "sha256:new"); err != nil {
		t.Fatal(err)
	}
	if got := read(); got["library/app:latest"] != (entry{"sha256:new", "sha256:new", "true"}) || got["me/other:latest"] != other || len(got) != 2 {
		t.Errorf("%+v", got)
	}
	if after, _ := os.Stat(p); !os.SameFile(before, after) {
		t.Error("the file was replaced, so Unraid would not see the change")
	}
	for _, empty := range []string{"", "[]", "{}", "null"} {
		write(empty)
		if err := noteForUnraid(p, "app", "sha256:new"); err != nil || len(read()) != 1 {
			t.Errorf("%q: %v", empty, err)
		}
	}
	write("{broken")
	if err := noteForUnraid(p, "app", "sha256:new"); err == nil {
		t.Error("an unreadable file must be left alone")
	}
	if raw, _ := os.ReadFile(p); string(raw) != "{broken" {
		t.Errorf("changed to %s", raw)
	}
}

func TestNoteInUnraidList(t *testing.T) {
	p := filepath.Join(t.TempDir(), "docker.json")
	const list = `{"web":{"running":true,"url":"http://h:1/?a=1&b=2","updated":"false"},"db":{"updated":"false"},"compose":{"template":null,"updated":null}}`
	if err := os.WriteFile(p, []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"web", "compose", "unknown"} {
		if err := noteInUnraidList(p, n); err != nil {
			t.Fatal(err)
		}
	}
	var got map[string]map[string]any
	raw, _ := os.ReadFile(p)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if w := got["web"]; w["updated"] != "true" || w["running"] != true || w["url"] != "http://h:1/?a=1&b=2" {
		t.Errorf("web: %v", w)
	}
	if got["db"]["updated"] != "false" || got["compose"]["updated"] != nil || len(got) != 3 {
		t.Errorf("others changed: %v", got)
	}
}

func TestMatchUnraidStatus(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.json")
	const start = `{
    "ghcr.io/me/app:dev": {"local": "sha256:old", "remote": "sha256:new", "status": "false"},
    "library/redis:7": {"local": "sha256:r", "remote": "sha256:r", "status": "true"},
    "me/stale:latest": {"local": "sha256:s", "remote": "sha256:s", "status": "false"},
    "me/newer:latest": {"local": "sha256:n1", "remote": "sha256:n2", "status": "false"},
    "me/undef:latest": {"local": null, "remote": null, "status": "undef"}
}`
	if err := os.WriteFile(p, []byte(start), 0600); err != nil {
		t.Fatal(err)
	}
	fixed, err := matchUnraidStatus(p, []unraidNote{
		{"app", "ghcr.io/me/app:dev", "sha256:new"}, // pulled outside Unraid
		{"redis", "redis:7", "sha256:r"},            // already right
		{"stale", "me/stale", "sha256:s"},           // right digest, wrong answer
		{"undef", "me/undef", "sha256:u"},           // never checked by Unraid
		{"unknown", "me/unknown", "sha256:x"},       // not on record
		{"empty", "ghcr.io/me/app:dev", ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(fixed) != "[app stale undef]" {
		t.Errorf("fixed %v", fixed)
	}
	var got map[string]map[string]any
	raw, _ := os.ReadFile(p)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string][3]any{
		"ghcr.io/me/app:dev": {"sha256:new", "sha256:new", "true"},
		"library/redis:7":    {"sha256:r", "sha256:r", "true"},
		"me/stale:latest":    {"sha256:s", "sha256:s", "true"},
		"me/newer:latest":    {"sha256:n1", "sha256:n2", "false"}, // no note: left alone
		"me/undef:latest":    {"sha256:u", "sha256:u", "true"},
	}
	for k, w := range want {
		if e := got[k]; e["local"] != w[0] || e["remote"] != w[1] || e["status"] != w[2] {
			t.Errorf("%s: %v", k, e)
		}
	}
	if len(got) != len(want) {
		t.Errorf("entries added: %v", got)
	}

	// Nothing to correct: the file is not written at all.
	before, _ := os.ReadFile(p)
	_ = os.Chmod(p, 0400)
	defer os.Chmod(p, 0600)
	fixed, err = matchUnraidStatus(p, []unraidNote{{"redis", "redis:7", "sha256:r"}})
	if err != nil || len(fixed) != 0 {
		t.Errorf("%v %v", fixed, err)
	}
	if after, _ := os.ReadFile(p); string(after) != string(before) {
		t.Error("written without a change")
	}
}

func TestMatchUnraidList(t *testing.T) {
	p := filepath.Join(t.TempDir(), "docker.json")
	const list = `{"app":{"running":true,"updated":"false"},"db":{"updated":"false"},"web":{"updated":"true"},"new":{"updated":"NULL"}}`
	if err := os.WriteFile(p, []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	fixed, err := matchUnraidList(p, []unraidNote{{"app", "me/app", "sha256:a"}, {"web", "me/web", "sha256:w"}, {"new", "me/new", "sha256:n"}, {"gone", "me/gone", "sha256:g"}})
	if err != nil || fmt.Sprint(fixed) != "[app]" {
		t.Fatalf("%v %v", fixed, err)
	}
	var got map[string]map[string]any
	raw, _ := os.ReadFile(p)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["app"]["updated"] != "true" || got["app"]["running"] != true || got["db"]["updated"] != "false" || got["new"]["updated"] != "NULL" {
		t.Errorf("%v", got)
	}
}
