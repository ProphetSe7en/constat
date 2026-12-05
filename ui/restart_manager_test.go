package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

type fakeRestartDocker struct {
	mu         sync.Mutex
	restarts   int
	stops      int
	health     string // what ContainerInspect reports
	running    bool
	restartErr error
	stopErr    error
	inspectErr error
}

func (f *fakeRestartDocker) ContainerRestart(ctx context.Context, id string, opts container.StopOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts++
	return f.restartErr
}

func (f *fakeRestartDocker) ContainerStop(ctx context.Context, id string, opts container.StopOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	return f.stopErr
}

func (f *fakeRestartDocker) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inspectErr != nil {
		return container.InspectResponse{}, f.inspectErr
	}
	resp := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			State: &container.State{Running: f.running, Health: &container.Health{Status: f.health}},
		},
		Config: &container.Config{Labels: map[string]string{"constat.restart": "true"}},
	}
	return resp, nil
}

func (f *fakeRestartDocker) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restarts, f.stops
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type restartHarness struct {
	rm       *RestartManager
	docker   *fakeRestartDocker
	clock    *fakeClock
	events   *EventBuffer
	notifyMu sync.Mutex
	notified int
}

func newRestartHarness(maxR int) *restartHarness {
	h := &restartHarness{
		docker: &fakeRestartDocker{health: "unhealthy", running: true},
		clock:  &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)},
		events: NewEventBuffer(100),
	}
	h.rm = NewRestartManager(h.docker, h.events, maxR, 300*time.Second)
	h.rm.now = h.clock.now
	h.rm.notifyExhausted = func(string, int) {
		h.notifyMu.Lock()
		h.notified++
		h.notifyMu.Unlock()
	}
	return h
}

// waitCounts waits for the async restart/stop goroutines to land.
func (h *restartHarness) waitCounts(t *testing.T, restarts, stops int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r, s := h.docker.counts()
		if r == restarts && s == stops {
			// Give any stray extra goroutine a moment to show itself.
			time.Sleep(20 * time.Millisecond)
			r, s = h.docker.counts()
			if r == restarts && s == stops {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d restarts / %d stops, got %d / %d", restarts, stops, r, s)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *restartHarness) countEvents(action string) int {
	n := 0
	for _, e := range h.events.List("", "app", 1000, 0) {
		if e.Action == action {
			n++
		}
	}
	return n
}

// One unhealthy event gives exactly one restart; events inside the
// cooldown wait for the retry loop; the budget ends in stop + notify.
func TestRestartManagerFullEscalation(t *testing.T) {
	h := newRestartHarness(3)
	ctx := context.Background()

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)

	// Unhealthy again 60 s later: inside the cooldown, no restart.
	h.clock.advance(60 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)

	// Retry loop before cooldown: still nothing.
	h.rm.retryDue(ctx)
	h.waitCounts(t, 1, 0)

	// Cooldown over: retry loop restarts (attempt 2).
	h.clock.advance(250 * time.Second)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 2, 0)

	// Attempt 3 from a fresh event after the cooldown.
	h.clock.advance(301 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 3, 0)

	// Still unhealthy after the last cooldown: stop, no fourth restart.
	h.clock.advance(301 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 3, 1)

	h.notifyMu.Lock()
	notified := h.notified
	h.notifyMu.Unlock()
	if notified != 1 {
		t.Fatalf("want 1 escalation notification, got %d", notified)
	}
	if got := h.countEvents("auto-restart-exhausted"); got != 1 {
		t.Fatalf("want 1 exhausted event, got %d", got)
	}
	if got := h.countEvents("auto-restart-attempted"); got != 3 {
		t.Fatalf("want 3 attempted events, got %d", got)
	}

	// After the stop the container starts with a fresh budget.
	h.clock.advance(10 * time.Minute)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 4, 1)
}

// A healthy spell shorter than the cooldown does not reset the counter.
func TestRestartManagerShortBlipKeepsCount(t *testing.T) {
	h := newRestartHarness(2)

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)

	// Healthy for 60 s only, then unhealthy once the restart cooldown is over.
	h.clock.advance(250 * time.Second)
	h.rm.OnHealthy("app")
	h.clock.advance(60 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 2, 0)

	// Same again: budget of 2 is spent, so this one stops.
	h.clock.advance(250 * time.Second)
	h.rm.OnHealthy("app")
	h.clock.advance(60 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 2, 1)
}

func TestRestartManagerLongHealthyResets(t *testing.T) {
	h := newRestartHarness(2)

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)
	h.clock.advance(301 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 2, 0)

	// Healthy for longer than the cooldown: next problem gets a fresh
	// budget, so it restarts instead of stopping.
	h.clock.advance(60 * time.Second)
	h.rm.OnHealthy("app")
	h.clock.advance(400 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 3, 0)
}

// The retry loop leaves a container alone once it is healthy again or
// no longer eligible.
func TestRestartManagerRetryChecksContainer(t *testing.T) {
	h := newRestartHarness(3)
	ctx := context.Background()

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)
	h.clock.advance(60 * time.Second)
	h.rm.OnUnhealthy("app", "id1")

	h.docker.mu.Lock()
	h.docker.health = "healthy"
	h.docker.mu.Unlock()
	h.clock.advance(300 * time.Second)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 1, 0)

	// Unhealthy again but excluded/disabled: still nothing.
	h.docker.mu.Lock()
	h.docker.health = "unhealthy"
	h.docker.mu.Unlock()
	h.rm.OnUnhealthy("app", "id1") // cooldown passed: this one restarts
	h.waitCounts(t, 2, 0)
	h.clock.advance(60 * time.Second)
	h.rm.OnUnhealthy("app", "id1") // waits
	h.rm.eligible = func(string, map[string]string) bool { return false }
	h.clock.advance(300 * time.Second)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 2, 0)
}

func TestRestartManagerSuppressed(t *testing.T) {
	h := newRestartHarness(3)
	h.rm.Suppress("app", 10*time.Minute)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 0, 0)

	h.clock.advance(11 * time.Minute)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)
}

// Suppression survives a healthy event (sequence runs rely on it).
func TestRestartManagerSuppressSurvivesHealthy(t *testing.T) {
	h := newRestartHarness(3)
	h.rm.Suppress("app", 10*time.Minute)
	h.rm.OnHealthy("app")
	if !h.rm.IsSuppressed("app") {
		t.Fatal("suppression lost on healthy event")
	}
}

func TestRestartManagerUnlimited(t *testing.T) {
	h := newRestartHarness(0)
	for i := 1; i <= 6; i++ {
		h.rm.OnUnhealthy("app", "id1")
		h.waitCounts(t, i, 0)
		h.clock.advance(301 * time.Second)
	}
}

func TestRestartManagerResetGivesFreshBudget(t *testing.T) {
	h := newRestartHarness(1)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)

	// Manual restart from the UI resets the budget.
	h.rm.Reset("app")
	h.clock.advance(301 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 2, 0)
}

func (f *fakeRestartDocker) set(fn func(f *fakeRestartDocker)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

// A failed restart call is not forgotten: the retry loop tries again once
// the cooldown is over.
func TestRestartManagerFailedRestartRetried(t *testing.T) {
	h := newRestartHarness(3)
	ctx := context.Background()
	h.docker.set(func(f *fakeRestartDocker) { f.restartErr = errors.New("daemon busy") })

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)

	h.docker.set(func(f *fakeRestartDocker) { f.restartErr = nil })
	h.clock.advance(301 * time.Second)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 2, 0)
}

// A failed inspect in the retry loop keeps the container marked.
func TestRestartManagerInspectErrorKeepsMark(t *testing.T) {
	h := newRestartHarness(3)
	ctx := context.Background()

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)
	h.clock.advance(60 * time.Second)
	h.rm.OnUnhealthy("app", "id1") // waits for the cooldown

	h.docker.set(func(f *fakeRestartDocker) { f.inspectErr = errors.New("timeout") })
	h.clock.advance(300 * time.Second)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 1, 0)

	h.docker.set(func(f *fakeRestartDocker) { f.inspectErr = nil })
	h.rm.retryDue(ctx)
	h.waitCounts(t, 2, 0)
}

// Unhealthy during a suppression (sequence run) is acted on once the
// suppression ends, even without a new Docker event.
func TestRestartManagerUnhealthyDuringSuppression(t *testing.T) {
	h := newRestartHarness(3)
	ctx := context.Background()
	h.rm.Suppress("app", 10*time.Minute)
	h.rm.OnUnhealthy("app", "id1")
	h.rm.retryDue(ctx)
	h.waitCounts(t, 0, 0)

	h.clock.advance(11 * time.Minute)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 1, 0)
}

// A failed stop at the end of the budget is retried after the cooldown,
// and only a real stop sends the notification.
func TestRestartManagerFailedStopRetried(t *testing.T) {
	h := newRestartHarness(1)
	ctx := context.Background()
	var statusMu sync.Mutex
	status := ""
	h.rm.setStatus = func(_, s string) { statusMu.Lock(); status = s; statusMu.Unlock() }

	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 0)

	h.docker.set(func(f *fakeRestartDocker) { f.stopErr = errors.New("stop timed out") })
	h.clock.advance(301 * time.Second)
	h.rm.OnUnhealthy("app", "id1")
	h.waitCounts(t, 1, 1)
	h.notifyMu.Lock()
	if h.notified != 0 {
		t.Fatalf("notified on a failed stop")
	}
	h.notifyMu.Unlock()

	h.docker.set(func(f *fakeRestartDocker) { f.stopErr = nil })
	h.clock.advance(301 * time.Second)
	h.rm.retryDue(ctx)
	h.waitCounts(t, 1, 2)
	h.notifyMu.Lock()
	notified := h.notified
	h.notifyMu.Unlock()
	if notified != 1 {
		t.Fatalf("want 1 notification after the real stop, got %d", notified)
	}
	statusMu.Lock()
	defer statusMu.Unlock()
	if status != "stopped-health" {
		t.Fatalf("want stopped-health badge, got %q", status)
	}
}
