package main

import (
	"testing"

	"github.com/docker/docker/api/types/container"
)

func pwBox(id, name, status, mode, started string) container.InspectResponse {
	return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
		ID:         id,
		Name:       "/" + name,
		State:      &container.State{Status: status, Running: status == "running", StartedAt: started},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(mode)},
	}}
}

func pwFind(t *testing.T, ps []ParentStatus, parent, dep string) DependentStatus {
	t.Helper()
	for _, p := range ps {
		if p.Name != parent {
			continue
		}
		for _, d := range p.Dependents {
			if d.Name == dep {
				return d
			}
		}
	}
	t.Fatalf("%s not found under %q in %+v", dep, parent, ps)
	return DependentStatus{}
}

const (
	vpnOld = "aaaaaaaaaaaa0000000000000000000000000000000000000000000000000000"
	vpnNew = "bbbbbbbbbbbb0000000000000000000000000000000000000000000000000000"
	vpn2   = "cccccccccccc0000000000000000000000000000000000000000000000000000"
	t1     = "2026-12-19T10:00:00.000000000Z"
	t2     = "2026-12-19T10:05:00.000000000Z"
	t3     = "2026-12-19T10:10:00.000000000Z"
)

func TestAssessParents(t *testing.T) {
	blocked := pwBox("d5", "blocked", "created", "container:"+vpnNew, "0001-01-01T00:00:00Z")
	blocked.State.Error = "cannot join network namespace of a non running container"

	list := []container.InspectResponse{
		pwBox(vpnNew, "vpn", "running", "bridge", t2),
		pwBox(vpn2, "vpn-two", "running", "bridge", t1),
		// Started after the parent: fine.
		pwBox("d1", "ok", "running", "container:"+vpnNew, t3),
		// Started before the parent's last start: cut off.
		pwBox("d2", "restarted", "running", "container:"+vpnNew, t1),
		// Points at the parent's old ID, which Constat remembers.
		pwBox("d3", "replaced", "running", "container:"+vpnOld, t1),
		// Stopped on purpose.
		pwBox("d4", "idle", "exited", "container:"+vpnNew, t1),
		blocked,
		// A second parent whose name starts like the first: its own.
		pwBox("d6", "other", "running", "container:"+vpn2, t3),
		// Points at a container nobody knows.
		pwBox("d7", "lost", "running", "container:dddddddddddd0000", t1),
		// Leftovers from an update are not looked at.
		pwBox("d8", "replaced-constat-old", "exited", "container:"+vpnOld, t1),
	}
	known := map[string]string{vpnOld: "vpn", "eeeeeeeeeeee": "gone-for-good"}
	ps := assessParents(list, known, false)

	check := func(dep, parent, status, action string) {
		t.Helper()
		d := pwFind(t, ps, parent, dep)
		if d.Status != status || d.Action != action {
			t.Errorf("%s: got %s/%s, want %s/%s (%s)", dep, d.Status, d.Action, status, action, d.Reason)
		}
	}
	check("ok", "vpn", pwOK, "")
	check("restarted", "vpn", pwLost, actRestart)
	check("replaced", "vpn", pwLost, actRecreate)
	check("idle", "vpn", pwStopped, "")
	check("blocked", "vpn", pwLost, actStart)
	check("other", "vpn-two", pwOK, "")
	check("lost", "", pwOrphaned, "")

	if known[vpnNew] != "vpn" || known[vpn2] != "vpn-two" {
		t.Errorf("current parents not remembered: %v", known)
	}
	if known[vpnOld] != "vpn" {
		t.Errorf("old ID still pointed at was forgotten: %v", known)
	}
	if _, ok := known["eeeeeeeeeeee"]; ok {
		t.Errorf("unused ID kept: %v", known)
	}

	// With the setting on, stopped dependents are started too.
	ps = assessParents(list, known, true)
	check("idle", "vpn", pwStopped, actStart)

	// Parent not running: nothing to do until it starts.
	list[0].State = &container.State{Status: "exited", StartedAt: t2}
	ps = assessParents(list, known, false)
	check("restarted", "vpn", pwWaiting, "")
	check("replaced", "vpn", pwWaiting, "")
	check("blocked", "vpn", pwWaiting, "")
}

func TestParentSettings(t *testing.T) {
	s := parentSettingsFrom(&ConfigData{ParentWatchEnabled: "true", ParentWatchSkip: "a, b", ParentWatchHealthTimeout: "5", ParentWatchWait: "30", ParentWatchFixOnStart: "false"})
	if !s.enabled || !s.skip["a"] || !s.skip["b"] || s.fixOnStart || s.fixedWait.Seconds() != 30 {
		t.Errorf("unexpected settings %+v", s)
	}
	if s.healthTimeout.Seconds() != 300 {
		t.Errorf("a timeout below 10 s should fall back to 300, got %s", s.healthTimeout)
	}
}

func TestParentRunMessage(t *testing.T) {
	title, text, ok := parentRunMessage(ParentRun{Parent: "vpn", Results: []RecreateResult{
		{Name: "qbit", Outcome: RecreateDone},
		{Name: "sab", Outcome: RecreateRolledBack, Error: "it did not start"},
	}})
	if ok || title != "Network repair needs a look: vpn" {
		t.Errorf("got %q ok=%v", title, ok)
	}
	want := "These containers use the network of vpn:\n- qbit: network back\n- sab: it did not start"
	if text != want {
		t.Errorf("got %q", text)
	}
}
