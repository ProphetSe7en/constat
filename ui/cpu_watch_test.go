package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

type fakeCPUDocker struct {
	mu       sync.Mutex
	restarts []string
	stops    []string
}

func (f *fakeCPUDocker) ContainerRestart(_ context.Context, id string, _ container.StopOptions) error {
	f.mu.Lock()
	f.restarts = append(f.restarts, id)
	f.mu.Unlock()
	return nil
}
func (f *fakeCPUDocker) ContainerStop(_ context.Context, id string, _ container.StopOptions) error {
	f.mu.Lock()
	f.stops = append(f.stops, id)
	f.mu.Unlock()
	return nil
}
func (f *fakeCPUDocker) ContainerInspect(context.Context, string) (container.InspectResponse, error) {
	return container.InspectResponse{}, nil
}
func (f *fakeCPUDocker) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.restarts), len(f.stops)
}

type cpuHarness struct {
	w     *CPUWatch
	d     *fakeCPUDocker
	clock time.Time
	cpu   map[string]float64 // docker stats percent; missing = not running
	mu    sync.Mutex
	said  []string
}

func newCPUHarness(t *testing.T, entries ...CPUWatchEntry) *cpuHarness {
	h := &cpuHarness{d: &fakeCPUDocker{}, clock: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), cpu: map[string]float64{}}
	h.w = &CPUWatch{
		docker:   h.d,
		hostCPUs: 12,
		sample: func(name string) (float64, bool) {
			v, ok := h.cpu[name]
			return v, ok
		},
		skip: func(string) bool { return false },
		emit: func(Event) {},
		notify: func(kind string, r cpuRule, _ float64, _ string) {
			h.mu.Lock()
			h.said = append(h.said, kind)
			h.mu.Unlock()
		},
		now:  func() time.Time { return h.clock },
		path: filepath.Join(t.TempDir(), "cpu-watch.json"),
	}
	h.w.init()
	h.w.SetRules(entries, false)
	return h
}

// run advances the clock in sample steps for d and ticks each time.
func (h *cpuHarness) run(d time.Duration) {
	for end := h.clock.Add(d); h.clock.Before(end); {
		h.clock = h.clock.Add(cpuSampleEvery)
		h.w.tick()
		h.settle()
	}
}

// settle waits for the restart/stop and notify goroutines.
func (h *cpuHarness) settle() {
	for i := 0; i < 200; i++ {
		h.w.mu.Lock()
		busy := false
		for _, s := range h.w.state {
			busy = busy || s.busy
		}
		h.w.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(2 * time.Millisecond)
}

func (h *cpuHarness) kinds() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.said...)
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCPURuleParsing(t *testing.T) {
	ok := []CPUWatchEntry{
		{Name: "sonarr", Cores: "0.9", Action: "warn-restart"},
		{Name: "plex", Cores: "6", Action: "warn", Window: "10"},
		{Name: "scan", Cores: "1", Action: "restart", Window: "15", MaxRestarts: "3", Period: "12"},
	}
	for _, e := range ok {
		if p := e.problem(); p != "" {
			t.Errorf("%+v: %s", e, p)
		}
	}
	r, _ := ok[2].rule()
	if r.period != 12*time.Hour || r.window != 15*time.Minute || r.maxRestarts != 3 {
		t.Errorf("defaults/conversion wrong: %+v", r)
	}
	if r, _ := ok[0].rule(); r.window != cpuDefaultWindow || r.period != cpuDefaultPeriod {
		t.Errorf("defaults not applied: %+v", r)
	}
	bad := []CPUWatchEntry{
		{Name: "", Cores: "1", Action: "warn"},
		{Name: "a b", Cores: "1", Action: "warn"},
		{Name: "x", Cores: "0", Action: "warn"},
		{Name: "x", Cores: "lots", Action: "warn"},
		{Name: "x", Cores: "1", Action: "reboot"},
		{Name: "x", Cores: "1", Action: "warn", Window: "0"},
		{Name: "x", Cores: "1", Action: "warn", MaxRestarts: "-1"},
		{Name: "x", Cores: "1", Action: "warn", Period: "soon"},
	}
	for _, e := range bad {
		if e.problem() == "" {
			t.Errorf("%+v accepted", e)
		}
	}
}

func TestCPUConfigRoundTrip(t *testing.T) {
	in := []CPUWatchEntry{
		{Name: "sonarr", Cores: "0.9", Action: "warn-restart"},
		{Name: "scan", Cores: "1", Action: "restart", Window: "15", MaxRestarts: "3", Period: "24h"},
	}
	lines := buildCPUWatchBlock(in)
	want := []string{"CPU_WATCH=(", `    "sonarr:0.9:warn-restart"`, `    "scan:1:restart:15:3:24h"`, ")"}
	if !eq(lines, want) {
		t.Fatalf("block = %q", lines)
	}
	for i, l := range lines[1:3] {
		if got := parseCPUWatchEntry(l); got == nil || *got != in[i] {
			t.Errorf("parse %q = %+v", l, got)
		}
	}
}

func TestCPUBurstDoesNotCount(t *testing.T) {
	h := newCPUHarness(t, CPUWatchEntry{Name: "app", Cores: "1", Action: "warn", Window: "15"})
	h.cpu["app"] = 20
	h.run(10 * time.Minute)
	h.cpu["app"] = 400 // a transcode starting: 4 cores for two minutes
	h.run(2 * time.Minute)
	h.cpu["app"] = 20
	h.run(10 * time.Minute)
	if k := h.kinds(); len(k) != 0 {
		t.Fatalf("burst caused %v", k)
	}
}

func TestCPUWarnOnceThenRecover(t *testing.T) {
	h := newCPUHarness(t, CPUWatchEntry{Name: "app", Cores: "0.9", Action: "warn", Window: "15"})
	h.cpu["app"] = 100 // stuck on one core
	h.run(14 * time.Minute)
	if k := h.kinds(); len(k) != 0 {
		t.Fatalf("acted before a full window: %v", k)
	}
	h.run(2 * time.Minute)
	h.run(30 * time.Minute)
	if k := h.kinds(); !eq(k, []string{"warn"}) {
		t.Fatalf("want one warning, got %v", k)
	}
	h.cpu["app"] = 5
	h.run(16 * time.Minute)
	if k := h.kinds(); !eq(k, []string{"warn", "recovered"}) {
		t.Fatalf("want recovery, got %v", k)
	}
	if r, s := h.d.counts(); r+s != 0 {
		t.Fatalf("warn rule touched the container: %d restarts %d stops", r, s)
	}
}

func TestCPUWarnThenRestart(t *testing.T) {
	h := newCPUHarness(t, CPUWatchEntry{Name: "app", Cores: "0.9", Action: "warn-restart", Window: "15"})
	h.cpu["app"] = 100
	h.run(16 * time.Minute)
	if k := h.kinds(); !eq(k, []string{"warn"}) {
		t.Fatalf("first window: %v", k)
	}
	if r, _ := h.d.counts(); r != 0 {
		t.Fatal("restarted before the second window")
	}
	h.run(15 * time.Minute)
	if r, _ := h.d.counts(); r != 1 {
		t.Fatalf("restarts after second window = %d", r)
	}
	if k := h.kinds(); !eq(k, []string{"warn", "restart"}) {
		t.Fatalf("got %v", k)
	}
}

func TestCPURestartLimitStops(t *testing.T) {
	h := newCPUHarness(t, CPUWatchEntry{Name: "app", Cores: "1", Action: "restart", Window: "5", MaxRestarts: "2", Period: "24h"})
	h.cpu["app"] = 150
	h.run(16 * time.Minute) // three full windows
	r, s := h.d.counts()
	if r != 2 || s != 1 {
		t.Fatalf("restarts %d stops %d, want 2 and 1", r, s)
	}
	if k := h.kinds(); !eq(k, []string{"restart", "restart", "stopped"}) {
		t.Fatalf("got %v", k)
	}
	// The count was kept on disk for the next Constat.
	h2 := &CPUWatch{path: h.w.path}
	h2.init()
	if len(h2.restarts["app"]) != 0 {
		t.Fatalf("counter not cleared after the stop: %v", h2.restarts)
	}
}

func TestCPURestartsRemembered(t *testing.T) {
	h := newCPUHarness(t, CPUWatchEntry{Name: "app", Cores: "1", Action: "restart", Window: "5", MaxRestarts: "5"})
	h.cpu["app"] = 150
	h.run(6 * time.Minute)
	h2 := &CPUWatch{path: h.w.path}
	h2.init()
	if len(h2.restarts["app"]) != 1 {
		t.Fatalf("restart not saved: %v", h2.restarts)
	}
}

func TestCPUStoppedOrUpdatingStartsOver(t *testing.T) {
	h := newCPUHarness(t, CPUWatchEntry{Name: "app", Cores: "1", Action: "warn", Window: "10"})
	h.cpu["app"] = 200
	h.run(8 * time.Minute)
	delete(h.cpu, "app") // stopped for a moment
	h.run(time.Minute)
	h.cpu["app"] = 200
	h.run(8 * time.Minute)
	if k := h.kinds(); len(k) != 0 {
		t.Fatalf("window did not start over: %v", k)
	}
	updating := true
	h.w.skip = func(string) bool { return updating }
	h.run(20 * time.Minute)
	if k := h.kinds(); len(k) != 0 {
		t.Fatalf("acted while being updated: %v", k)
	}
}

func TestCPUPausedDoesNothing(t *testing.T) {
	h := newCPUHarness(t)
	h.w.SetRules([]CPUWatchEntry{{Name: "app", Cores: "1", Action: "restart", Window: "5"}}, true)
	h.cpu["app"] = 300
	h.run(20 * time.Minute)
	if r, _ := h.d.counts(); r != 0 || len(h.kinds()) != 0 {
		t.Fatal("paused rules acted")
	}
	st := h.w.Status(context.Background())
	if !st.Paused || len(st.Rules) != 1 || st.Rules[0].Average < 2.9 || !st.Rules[0].Full {
		t.Fatalf("status while paused: %+v", st)
	}
}

func TestCPULimitMaths(t *testing.T) {
	cases := []struct {
		nano, quota, period int64
		set                 string
		want                float64
	}{
		{0, 0, 0, "", 0},
		{2e9, 0, 0, "", 2},
		{0, 150000, 100000, "", 1.5},
		{0, 0, 0, "0-3,8", 5},
		{4e9, 0, 0, "0-1", 2},
	}
	for _, c := range cases {
		if got := cpuLimitCores(c.nano, c.quota, c.period, c.set); got != c.want {
			t.Errorf("%+v = %v", c, got)
		}
	}
	if coresText(0.9) != "0.9 cores" || coresText(1) != "1 core" || coresText(2.456) != "2.46 cores" {
		t.Error("coresText")
	}
}
