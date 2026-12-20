package main

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type memHarness struct {
	w      *MemoryWatch
	d      *fakeCPUDocker
	clock  time.Time
	mem    map[string]memReading // missing = not running
	mu     sync.Mutex
	said   []string
	status map[string]string
}

func newMemHarness(t *testing.T, entries ...MemoryWatchEntry) *memHarness {
	h := &memHarness{d: &fakeCPUDocker{}, clock: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), mem: map[string]memReading{}, status: map[string]string{}}
	h.w = &MemoryWatch{
		docker: h.d,
		read: func(name string) (memReading, bool) {
			v, ok := h.mem[name]
			return v, ok
		},
		skip: func(string) bool { return false },
		emit: func(Event) {},
		notify: func(kind string, _ memRule, _ uint64, _ time.Duration, _ string) {
			h.mu.Lock()
			h.said = append(h.said, kind)
			h.mu.Unlock()
		},
		setStatus: func(name, st string) { h.status[name] = st },
		now:       func() time.Time { return h.clock },
		path:      filepath.Join(t.TempDir(), "memory-watch.json"),
	}
	h.w.init()
	h.w.SetRules(entries, false, 30*time.Second, 300*time.Second)
	return h
}

func (h *memHarness) set(name string, total, process uint64) {
	h.mem[name] = memReading{total: total, process: process, startedAt: "t0"}
}

// run polls every 30 s for d.
func (h *memHarness) run(d time.Duration) {
	for end := h.clock.Add(d); h.clock.Before(end); {
		h.clock = h.clock.Add(30 * time.Second)
		h.w.tick()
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
}

func (h *memHarness) kinds() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.said...)
}

func TestParseMemLimit(t *testing.T) {
	for in, want := range map[string]uint64{"25g": 25 * gib, "1.5g": 3 * gib / 2, "512m": 512 << 20, "512M": 512 << 20, "100k": 100 << 10, "2048": 2048} {
		if got, ok := parseMemLimit(in); !ok || got != want {
			t.Errorf("%s: %d %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", "g", "-1g", "lots", "0m"} {
		if _, ok := parseMemLimit(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The rules on the reference server: warn at 18g, restart at 25g with a
// limit of 5, total memory, default duration.
func TestMemExistingRulesUnchanged(t *testing.T) {
	h := newMemHarness(t,
		MemoryWatchEntry{Name: "qb", Limit: "18g", Action: "warn", Duration: "300"},
		MemoryWatchEntry{Name: "qb", Limit: "25g", Action: "restart", Duration: "300", MaxTriggers: "5"},
		MemoryWatchEntry{Name: "qb", Limit: "18g", Action: "warn"},
	)
	// Process memory is low; the rules measure total.
	h.set("qb", 20*gib, 2*gib)
	h.run(4 * time.Minute)
	if k := h.kinds(); len(k) != 0 {
		t.Fatalf("acted before 300 s: %v", k)
	}
	h.run(90 * time.Second)
	if k := h.kinds(); !eq(k, []string{"warn", "warn"}) {
		t.Fatalf("after 5 min: %v", k)
	}
	// Repeats every duration while still above, as the script did.
	h.run(5 * time.Minute)
	if k := h.kinds(); len(k) != 4 {
		t.Fatalf("repeat: %v", k)
	}
	if r, _ := h.d.counts(); r != 0 {
		t.Fatal("restarted below 25g")
	}
	h.set("qb", 26*gib, 2*gib)
	h.run(5*time.Minute + 30*time.Second)
	if r, _ := h.d.counts(); r != 1 {
		t.Fatalf("restarts %d", r)
	}
	h.set("qb", 1*gib, 1*gib)
	h.run(time.Minute)
	k := h.kinds()
	if k[len(k)-1] != "recovered" {
		t.Fatalf("no recovery: %v", k)
	}
}

func TestMemShortPeakDoesNotCount(t *testing.T) {
	h := newMemHarness(t, MemoryWatchEntry{Name: "a", Limit: "1g", Action: "restart", Duration: "120"})
	for i := 0; i < 10; i++ {
		h.set("a", 2*gib, 0)
		h.run(90 * time.Second)
		h.set("a", gib/2, 0)
		h.run(30 * time.Second)
	}
	if r, _ := h.d.counts(); r != 0 || len(h.kinds()) != 0 {
		t.Fatalf("acted on peaks: %d %v", r, h.kinds())
	}
}

func TestMemProcessMetric(t *testing.T) {
	h := newMemHarness(t, MemoryWatchEntry{Name: "a", Limit: "4g", Action: "warn", Duration: "60", Metric: "process"})
	h.set("a", 10*gib, 3*gib)
	h.run(3 * time.Minute)
	if len(h.kinds()) != 0 {
		t.Fatal("warned on total memory")
	}
	h.set("a", 10*gib, 5*gib)
	h.run(90 * time.Second)
	if k := h.kinds(); !eq(k, []string{"warn"}) {
		t.Fatalf("%v", k)
	}
}

func TestMemWarnThenRestart(t *testing.T) {
	h := newMemHarness(t, MemoryWatchEntry{Name: "a", Limit: "1g", Action: "warn-restart", Duration: "120"})
	h.set("a", 2*gib, 2*gib)
	h.run(150 * time.Second)
	if k := h.kinds(); !eq(k, []string{"warn"}) {
		t.Fatalf("first: %v", k)
	}
	if r, _ := h.d.counts(); r != 0 {
		t.Fatal("restarted with the warning")
	}
	h.run(120 * time.Second)
	if r, _ := h.d.counts(); r != 1 {
		t.Fatalf("restarts %d, %v", r, h.kinds())
	}
	if k := h.kinds(); !eq(k, []string{"warn", "restart"}) {
		t.Fatalf("%v", k)
	}
	// After the restart it warns first again.
	h.run(150 * time.Second)
	if k := h.kinds(); !eq(k, []string{"warn", "restart", "warn"}) {
		t.Fatalf("again: %v", k)
	}
}

func TestMemRestartLimitStops(t *testing.T) {
	h := newMemHarness(t, MemoryWatchEntry{Name: "a", Limit: "1g", Action: "restart", Duration: "60", MaxTriggers: "2", MaxWindow: "24h"})
	h.set("a", 2*gib, 2*gib)
	h.run(5 * time.Minute)
	r, s := h.d.counts()
	if r != 2 || s != 1 {
		t.Fatalf("restarts %d stops %d: %v", r, s, h.kinds())
	}
	if h.status["a"] != "stopped-mem" {
		t.Fatalf("status %q", h.status["a"])
	}
	if c := h.w.Triggers()["a:0"]; c == nil || c.Count != 0 || c.Max != 2 {
		t.Fatalf("count after stop: %+v", c)
	}
}

func TestMemRestartsRemembered(t *testing.T) {
	e := MemoryWatchEntry{Name: "a", Limit: "1g", Action: "restart", Duration: "60", MaxTriggers: "3"}
	h := newMemHarness(t, e)
	h.set("a", 2*gib, 2*gib)
	h.run(90 * time.Second)
	if r, _ := h.d.counts(); r != 1 {
		t.Fatalf("restarts %d", r)
	}
	h2 := &MemoryWatch{path: h.w.path, now: h.w.now}
	h2.init()
	h2.SetRules([]MemoryWatchEntry{e}, false, 0, 0)
	if c := h2.Triggers()["a:0"]; c == nil || c.Count != 1 {
		t.Fatalf("after reload: %+v", c)
	}
}

func TestMemStoppedOrRestartedStartsOver(t *testing.T) {
	h := newMemHarness(t, MemoryWatchEntry{Name: "a", Limit: "1g", Action: "restart", Duration: "120"})
	h.set("a", 2*gib, 2*gib)
	h.run(90 * time.Second)
	delete(h.mem, "a")
	h.run(30 * time.Second)
	h.set("a", 2*gib, 2*gib)
	h.run(90 * time.Second)
	if r, _ := h.d.counts(); r != 0 {
		t.Fatal("timer kept across a stop")
	}
	// Restarted from elsewhere: new start time.
	h.mem["a"] = memReading{total: 2 * gib, startedAt: "t1"}
	h.run(90 * time.Second)
	if r, _ := h.d.counts(); r != 0 {
		t.Fatal("timer kept across an outside restart")
	}
	h.run(60 * time.Second)
	if r, _ := h.d.counts(); r != 1 {
		t.Fatal("never restarted")
	}
}

func TestMemPausedAndBadRules(t *testing.T) {
	h := newMemHarness(t)
	h.w.SetRules([]MemoryWatchEntry{
		{Name: "a", Limit: "1g", Action: "restart", Duration: "60"},
		{Name: "b", Limit: "lots", Action: "warn"},
	}, true, 0, 0)
	h.set("a", 2*gib, 2*gib)
	h.run(10 * time.Minute)
	if r, _ := h.d.counts(); r != 0 || len(h.kinds()) != 0 {
		t.Fatal("acted while paused")
	}
	if c := h.w.Triggers()[":1"]; c == nil || c.Problem == "" {
		t.Fatalf("bad rule not reported: %+v", h.w.Triggers())
	}
}

func TestMemTriggersShowSince(t *testing.T) {
	h := newMemHarness(t, MemoryWatchEntry{Name: "a", Limit: "1g", Action: "warn-restart", Duration: "120"})
	h.set("a", 2*gib, 2*gib)
	h.run(60 * time.Second)
	c := h.w.Triggers()["a:0"]
	if c == nil || c.Since == 0 || c.Warned || c.Duration != 120 {
		t.Fatalf("%+v", c)
	}
	h.run(90 * time.Second)
	if c := h.w.Triggers()["a:0"]; !c.Warned || c.Last == 0 {
		t.Fatalf("%+v", c)
	}
}

func TestMemWording(t *testing.T) {
	if s := formatBytesIEC(25 * gib); s != "25.00 GiB" {
		t.Error(s)
	}
	if s := durText(305 * time.Second); s != "5m 5s" {
		t.Error(s)
	}
	if s := durText(3725 * time.Second); s != "1h 2m" {
		t.Error(s)
	}
}
