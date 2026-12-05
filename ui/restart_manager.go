package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
)

// RestartManager is the only auto-restart engine in Constat. It acts on
// containers labelled `constat.restart=true` (label name configurable)
// when Docker reports them unhealthy.
//
// Rules, matching what constat.conf documents:
//
//   - RESTART_COOLDOWN is the minimum time between two restarts of the
//     same container. An unhealthy event inside the cooldown is not
//     dropped: the container is marked pending and the retry loop
//     restarts it once the cooldown has passed and it is still unhealthy.
//   - MAX_RESTARTS is the number of restarts allowed without recovery.
//     When the budget is spent and the container is still unhealthy after
//     the last cooldown, Constat stops it, notifies Discord + Gotify and
//     emits "auto-restart-exhausted". 0 means restart indefinitely.
//   - The attempt counter resets once the container has stayed healthy
//     for at least RESTART_COOLDOWN.
//
// Events written to the shared EventBuffer:
//
//	restart/auto-restart-attempted  one per restart issued
//	restart/auto-restart-recovered  container went healthy after a restart
//	restart/auto-restart-exhausted  budget spent, container stopped
//	health/stopped                  same moment, for the UI event feed
//
// SequenceExecutor consumes the exhausted event for OnRequiredFailure.
//
// Loop prevention: before SequenceExecutor itself stops or starts a
// container it calls Suppress(name, dur) so the unhealthy/healthy churn
// the sequence creates does not feed back into the manager.
type RestartManager struct {
	docker restartDocker
	events *EventBuffer

	// eligible re-checks label, UI override and exclude list for the
	// retry loop. Nil means every container passed in is eligible.
	eligible func(name string, labels map[string]string) bool
	// notifyExhausted sends the Discord/Gotify escalation. Nil in tests.
	notifyExhausted func(name string, maxRestarts int)
	// setStatus sets the transient health-column badge ("stopped-health").
	// Nil in tests.
	setStatus func(name, status string)

	now         func() time.Time
	stopTimeout int
	retryEvery  time.Duration

	mu     sync.Mutex
	states map[string]*restartState

	cfgMu       sync.RWMutex
	maxRestarts int // 0 = unlimited
	cooldown    time.Duration
}

// restartDocker is the subset of the Docker client the manager needs.
// *client.Client satisfies it; tests use a fake.
type restartDocker interface {
	ContainerRestart(ctx context.Context, id string, opts container.StopOptions) error
	ContainerStop(ctx context.Context, id string, opts container.StopOptions) error
	ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error)
}

type restartState struct {
	id              string
	attempts        int
	lastRestart     time.Time
	unhealthy       bool      // waiting for a restart decision
	healthySince    time.Time // set when healthy after at least one attempt
	waitLogged      bool      // "waiting for cooldown" logged once per wait
	suppressedUntil time.Time
}

// NewRestartManager creates a manager seeded with the current MAX_RESTARTS
// + RESTART_COOLDOWN values. SetConfig may be called later when the user
// edits Settings.
func NewRestartManager(docker restartDocker, events *EventBuffer, maxRestarts int, cooldown time.Duration) *RestartManager {
	rm := &RestartManager{
		docker:      docker,
		events:      events,
		now:         time.Now,
		stopTimeout: 30,
		retryEvery:  15 * time.Second,
		states:      make(map[string]*restartState),
	}
	rm.SetConfig(maxRestarts, cooldown)
	return rm
}

// SetConfig swaps the live MaxRestarts / RestartCooldown values. Existing
// per-container state is kept, so a change mid-flight only affects future
// decisions. maxRestarts 0 means unlimited; negative falls back to 3.
func (rm *RestartManager) SetConfig(maxRestarts int, cooldown time.Duration) {
	if maxRestarts < 0 {
		maxRestarts = 3
	}
	if cooldown < time.Second {
		cooldown = 300 * time.Second
	}
	rm.cfgMu.Lock()
	rm.maxRestarts = maxRestarts
	rm.cooldown = cooldown
	rm.cfgMu.Unlock()
}

func (rm *RestartManager) snapshotConfig() (int, time.Duration) {
	rm.cfgMu.RLock()
	defer rm.cfgMu.RUnlock()
	return rm.maxRestarts, rm.cooldown
}

// Suppress mutes auto-restart tracking for `name` until now+dur. Used by
// SequenceExecutor before it stops or starts a container, so the resulting
// unhealthy/healthy churn does not feed back into the manager and trigger
// a recursive sequence run. SequenceExecutor's stopped/started state
// triggers also honor this via IsSuppressed.
func (rm *RestartManager) Suppress(name string, dur time.Duration) {
	if name == "" || dur <= 0 {
		return
	}
	until := rm.now().Add(dur)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	s := rm.stateLocked(name)
	if until.After(s.suppressedUntil) {
		s.suppressedUntil = until
	}
}

// IsSuppressed reports whether `name` is currently within a Suppress
// window.
func (rm *RestartManager) IsSuppressed(name string) bool {
	if rm == nil || name == "" {
		return false
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	s, ok := rm.states[name]
	if !ok {
		return false
	}
	return rm.suppressedLocked(s)
}

// Reset clears the tracked state for `name`. Called when the container
// is manually started/restarted via the API, so the user gets a fresh
// restart budget.
func (rm *RestartManager) Reset(name string) {
	if name == "" {
		return
	}
	rm.mu.Lock()
	delete(rm.states, name)
	rm.mu.Unlock()
}

// OnUnhealthy is called from processDockerEvent when an eligible container
// (label set, not disabled in the UI, not excluded) turns unhealthy.
// Never blocks the Docker event stream: restarts and stops run in a
// goroutine.
func (rm *RestartManager) OnUnhealthy(name, id string) {
	if rm == nil || name == "" || id == "" {
		return
	}
	_, cooldown := rm.snapshotConfig()
	now := rm.now()

	rm.mu.Lock()
	s := rm.stateLocked(name)
	s.id = id
	s.unhealthy = true
	if rm.suppressedLocked(s) {
		// Remember it: Docker sends no second event while it stays
		// unhealthy, so the retry loop acts once the suppression ends.
		rm.mu.Unlock()
		return
	}
	if !s.healthySince.IsZero() {
		if now.Sub(s.healthySince) >= cooldown {
			// Stayed healthy long enough: this is a new problem, not
			// the same one coming back. Fresh budget.
			s.attempts = 0
			s.lastRestart = time.Time{}
			log.Printf("RestartManager: %s was healthy for %s, restart counter reset", name, now.Sub(s.healthySince).Round(time.Second))
		}
		s.healthySince = time.Time{}
	}
	rm.mu.Unlock()

	rm.decide(name)
}

// OnHealthy is called from processDockerEvent when a container turns
// healthy. The attempt counter is kept until the container has been
// healthy for a full cooldown (checked at the next unhealthy event).
func (rm *RestartManager) OnHealthy(name string) {
	if rm == nil || name == "" {
		return
	}
	rm.mu.Lock()
	s, ok := rm.states[name]
	if !ok {
		rm.mu.Unlock()
		return
	}
	s.unhealthy = false
	s.waitLogged = false
	if s.attempts == 0 {
		if !rm.suppressedLocked(s) {
			delete(rm.states, name)
		}
		rm.mu.Unlock()
		return
	}
	s.healthySince = rm.now()
	rm.mu.Unlock()
	rm.emit(name, "restart", "auto-restart-recovered", "")
}

// decide restarts, waits or gives up for one unhealthy container.
func (rm *RestartManager) decide(name string) {
	maxR, cooldown := rm.snapshotConfig()
	now := rm.now()

	rm.mu.Lock()
	s, ok := rm.states[name]
	if !ok || !s.unhealthy || rm.suppressedLocked(s) {
		rm.mu.Unlock()
		return
	}
	if !s.lastRestart.IsZero() {
		if wait := cooldown - now.Sub(s.lastRestart); wait > 0 {
			if !s.waitLogged {
				s.waitLogged = true
				log.Printf("RestartManager: %s still unhealthy, next check in %s (cooldown %s)", name, wait.Round(time.Second), cooldown)
			}
			rm.mu.Unlock()
			return
		}
	}
	id := s.id
	if maxR > 0 && s.attempts >= maxR {
		// Budget spent. Forget the container so a later manual start
		// begins with a fresh budget, the same way the old script did.
		delete(rm.states, name)
		rm.mu.Unlock()
		go rm.giveUp(name, id, maxR)
		return
	}
	s.attempts++
	s.lastRestart = now
	s.unhealthy = false // the restart produces a new health verdict
	s.waitLogged = false
	attempt := s.attempts
	rm.mu.Unlock()

	go rm.performRestart(name, id, attempt, maxR)
}

// Run drives the retry loop until ctx is cancelled. Docker sends
// health_status:unhealthy once per state change, so a container that went
// unhealthy inside the cooldown gets no second event. The loop picks those
// up once the cooldown has passed.
func (rm *RestartManager) Run(ctx context.Context) {
	t := time.NewTicker(rm.retryEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rm.retryDue(ctx)
		}
	}
}

// retryDue re-checks every container still marked unhealthy: waiting for
// its cooldown, unhealthy during a suppression that has ended, or left
// over after a failed restart or stop. Only containers whose cooldown is
// over are inspected.
func (rm *RestartManager) retryDue(ctx context.Context) {
	_, cooldown := rm.snapshotConfig()
	now := rm.now()

	type due struct{ name, id string }
	var list []due
	rm.mu.Lock()
	for name, s := range rm.states {
		if s.unhealthy && (s.lastRestart.IsZero() || now.Sub(s.lastRestart) >= cooldown) && !rm.suppressedLocked(s) {
			list = append(list, due{name, s.id})
		}
	}
	rm.mu.Unlock()

	for _, d := range list {
		unhealthy, known := rm.stillUnhealthy(ctx, d.name, d.id)
		if !known {
			continue // inspect failed; keep the mark and try next tick
		}
		if !unhealthy {
			rm.mu.Lock()
			if s, ok := rm.states[d.name]; ok {
				s.unhealthy = false
				s.waitLogged = false
			}
			rm.mu.Unlock()
			continue
		}
		rm.decide(d.name)
	}
}

// stillUnhealthy confirms the container is running, unhealthy and still
// eligible before the retry loop acts on it. known is false when Docker
// could not be asked; the caller then keeps its state and tries again.
func (rm *RestartManager) stillUnhealthy(ctx context.Context, name, id string) (unhealthy, known bool) {
	ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := rm.docker.ContainerInspect(ictx, id)
	if err != nil {
		return false, false
	}
	if info.ContainerJSONBase == nil || info.State == nil || !info.State.Running || info.State.Health == nil {
		return false, true
	}
	if info.State.Health.Status != "unhealthy" {
		return false, true
	}
	if rm.eligible != nil {
		var labels map[string]string
		if info.Config != nil {
			labels = info.Config.Labels
		}
		if !rm.eligible(name, labels) {
			return false, true
		}
	}
	return true, true
}

// performRestart issues the ContainerRestart call and emits an
// auto-restart-attempted event. A failed call still counts as an attempt.
func (rm *RestartManager) performRestart(name, id string, attempt, maxR int) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	timeout := rm.stopTimeout
	err := rm.docker.ContainerRestart(ctx, id, container.StopOptions{Timeout: &timeout})
	detail := ""
	if err != nil {
		detail = err.Error()
		log.Printf("RestartManager: %s restart %s failed: %v", name, attemptLabel(attempt, maxR), err)
		// The container may still be running unhealthy, and Docker sends
		// no new event for that. Keep it marked so the retry loop checks
		// it again after the cooldown.
		rm.mu.Lock()
		if s, ok := rm.states[name]; ok {
			s.unhealthy = true
		}
		rm.mu.Unlock()
	} else {
		log.Printf("RestartManager: %s unhealthy, restarted (%s)", name, attemptLabel(attempt, maxR))
	}
	rm.emit(name, "restart", "auto-restart-attempted", detail)
}

// giveUp stops a container that is still unhealthy after its last allowed
// restart, then notifies. If the stop fails the container is put back as
// spent-and-unhealthy, so the retry loop tries the stop again after the
// cooldown instead of losing track of it.
func (rm *RestartManager) giveUp(name, id string, maxR int) {
	log.Printf("RestartManager: %s hit max restarts (%d) without recovery, stopping container", name, maxR)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	timeout := rm.stopTimeout
	if err := rm.docker.ContainerStop(ctx, id, container.StopOptions{Timeout: &timeout}); err != nil {
		log.Printf("RestartManager: %s stop failed, will try again after the cooldown: %v", name, err)
		rm.mu.Lock()
		s := rm.stateLocked(name)
		s.id = id
		s.attempts = maxR
		s.lastRestart = rm.now()
		s.unhealthy = true
		s.waitLogged = true // already explained in the line above
		rm.mu.Unlock()
		return
	}

	rm.emit(name, "restart", "auto-restart-exhausted", "")
	rm.emit(name, "health", "stopped", fmt.Sprintf("Stopped after %d unhealthy restarts without recovery", maxR))
	if rm.setStatus != nil {
		rm.setStatus(name, "stopped-health")
	}
	if rm.notifyExhausted != nil {
		rm.notifyExhausted(name, maxR)
	}
}

func attemptLabel(attempt, maxR int) string {
	if maxR <= 0 {
		return fmt.Sprintf("attempt %d, no limit", attempt)
	}
	return fmt.Sprintf("attempt %d/%d", attempt, maxR)
}

// stateLocked returns the state for name, creating it. Caller holds rm.mu.
func (rm *RestartManager) stateLocked(name string) *restartState {
	s, ok := rm.states[name]
	if !ok {
		s = &restartState{}
		rm.states[name] = s
	}
	return s
}

func (rm *RestartManager) suppressedLocked(s *restartState) bool {
	return !s.suppressedUntil.IsZero() && rm.now().Before(s.suppressedUntil)
}

func (rm *RestartManager) emit(name, typ, action, detail string) {
	if rm.events == nil {
		return
	}
	rm.events.Add(Event{
		Timestamp: rm.now(),
		Container: name,
		Type:      typ,
		Action:    action,
		Detail:    detail,
	})
}
