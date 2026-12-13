package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// Sentinel errors for typed error checking in handlers
var (
	ErrAlreadyRunning = errors.New("another sequence is already running")
	// errCascadeQueued: an automatic reaction arrived during another run
	// and waits in the queue.
	errCascadeQueued = errors.New("queued after the current run")
	ErrQueueFull      = errors.New("the queue is full")
	ErrAlreadyQueued  = errors.New("this sequence is already queued for that action")
	ErrChainLoop      = errors.New("that chain would loop back to this sequence")
	ErrChainTarget    = errors.New("the sequence to start next does not exist")
	ErrSeqNotFound    = errors.New("sequence not found")
	ErrNotRunning     = errors.New("no sequence is running")
)

// sequencesPath is a var so tests can point it at a temp dir.
var sequencesPath = "/config/sequences.json"

// reservedSlugs are IDs that conflict with API routes
var reservedSlugs = map[string]bool{
	"stream": true, "abort": true, "status": true,
	"start": true, "stop": true, "restart": true,
}

// Sequence is a saved, ordered list of stages of containers.
//
// Stages is the stored form (schema v2, see sequence_model.go). Steps is the
// v1 form: read from old files and still accepted in API bodies, then
// converted to Stages; it is never written to disk or returned.
//
// The trigger fields keep their v1 JSON names. "Required" in them now means
// a Critical stage item.
type Sequence struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Description   string    `json:"description,omitempty"`
	Icon          string    `json:"icon,omitempty"`
	SchemaVersion int       `json:"schemaVersion,omitempty"`
	Stages        []Stage   `json:"stages,omitempty"`
	Steps         []SeqStep `json:"steps,omitempty"`
	LastRun       string    `json:"lastRun,omitempty"`
	LastResult    string    `json:"lastResult,omitempty"`
	// OnRequiredFailure controls what happens when one of the Critical
	// items' container goes down for longer than the failure delay, or is
	// reported by the auto-restart manager as exhausted.
	// "" / "none" = do nothing. "stop" = run StopSequence on this sequence.
	OnRequiredFailure string `json:"onRequiredFailure,omitempty"`
	// OnRequiredFailureDelaySeconds is how many seconds we wait after a
	// Required container goes down before firing the failure cascade.
	// Lets quick restarts (Restart button, docker restart) complete
	// without triggering the cascade. nil = use system default (30s);
	// 0 = fire immediately (useful for tightly-coupled dependencies
	// like databases where the dependents can't function for even a
	// brief outage); 1-300 = wait that many seconds.
	OnRequiredFailureDelaySeconds *int `json:"onRequiredFailureDelaySeconds,omitempty"`
	// OnRequiredRecovery controls what happens when a Required step's
	// container is reported recovered by the auto-restart manager (back
	// to healthy within budget). "" / "none" = do nothing. "restart" =
	// run RestartSequence on this sequence.
	OnRequiredRecovery string `json:"onRequiredRecovery,omitempty"`
	// ThenStart is the ID of the sequence that follows this one in a fixed
	// chain. A manual start runs the chain forward through the queue, a
	// stop runs it in reverse (the last sequence first). Loops are refused.
	ThenStart string `json:"thenStart,omitempty"`
	// OnChainFailure is what a chain run does when this sequence fails to
	// start (a critical item did not come up):
	//   - "" (stop): the rest of the chain is not started.
	//   - "continue": the chain goes on with the next sequence.
	//   - "retry": run this sequence again, up to ChainRetries more times
	//     with ChainRetryDelaySeconds between, then stop the chain. A new
	//     attempt skips containers that already run, so it picks up from
	//     the stage that failed.
	// Only applies to starts in a chain run; stops always go on.
	OnChainFailure         string `json:"onChainFailure,omitempty"`
	ChainRetries           int    `json:"chainRetries,omitempty"`
	ChainRetryDelaySeconds int    `json:"chainRetryDelaySeconds,omitempty"`
	// Notify: when a finished run sends a Discord/Gotify message.
	// "" = never, "failure" = when it fails, "always" = every run.
	// A run cancelled by hand never notifies.
	Notify string `json:"notify,omitempty"`
}

const (
	notifyNever   = ""
	notifyFailure = "failure"
	notifyAlways  = "always"
)

const (
	chainFailStop     = ""
	chainFailContinue = "continue"
	chainFailRetry    = "retry"

	defaultChainRetries = 3
	maxChainRetries     = 10
	maxChainRetryDelay  = 600 // 0 (the default) retries at once
)

// SeqStep is a single container in a v1 sequence. Kept for reading old
// files and old API bodies; see sequence_model.go.
//
// Required vs SkipRequired:
//   - Required = "this step is a checkpoint AND a dependency for everything
//     after it". If it fails, subsequent non-SkipRequired steps are skipped.
//   - SkipRequired = "bypass the Required-failure rule": run this step in
//     its declared position even if a previous Required step failed.
//     Mutually exclusive with Required (a Required step IS the dependency,
//     so Required+SkipRequired is meaningless and rejected by validation).
//
// A step that is neither Required nor SkipRequired is "ordinary": it shares
// the parallel group of its preceding Required step and is skipped if
// upstream Required fails.
//
// DelaySeconds is honored on every step regardless of Required: after the
// container is started (and Wait healthy has passed if set) the executor
// waits this many seconds before reporting the step done. For Required
// steps this gates the next group; for ordinary steps it extends the
// parallel group's total runtime. Useful when a container reports running
// or healthy but still needs a few seconds to fully initialise.
type SeqStep struct {
	Container     string `json:"container"`
	Required      bool   `json:"required"`
	WaitHealthy   bool   `json:"waitHealthy"`
	DelaySeconds  int    `json:"delaySeconds,omitempty"`
	SkipRequired  bool   `json:"skipRequired,omitempty"`
}

// SeqExecution is the runtime state of a running sequence
type SeqExecution struct {
	SequenceID  string         `json:"sequenceId"`
	Mode        string         `json:"mode"` // start, stop, restart
	Phase       string         `json:"phase,omitempty"` // stopping, starting, waiting-healthy, waiting-grace-Ns
	Status      string         `json:"status"` // running, complete, failed, aborted
	CurrentStep int            `json:"currentStep"`
	TotalSteps  int            `json:"totalSteps"`
	StartedAt   time.Time      `json:"startedAt"`
	Elapsed     float64        `json:"elapsed"`
	Steps       []SeqStepState `json:"steps"`
	Error       string         `json:"error,omitempty"`
	// PhaseStartedAt records when the current Phase began. Used by the
	// frontend to compute live countdowns (e.g., the cascade-restart
	// grace-delay phase) without polling the backend each second.
	PhaseStartedAt time.Time `json:"phaseStartedAt,omitempty"`
	// RunID ties together every event emitted during this run. The same ID
	// is reused across phase transitions (restart mode's stop→start phases,
	// cascade mode's stop→restart cascade) so the UI groups all events
	// from one logical run under a single expandable parent.
	RunID string `json:"runId,omitempty"`
	// ChainID is set when the run is part of a chain run (ThenStart); every
	// run of that chain shares it.
	ChainID string `json:"chainId,omitempty"`
	// Attempt and MaxAttempts count tries when OnChainFailure is "retry".
	Attempt     int `json:"attempt,omitempty"`
	MaxAttempts int `json:"maxAttempts,omitempty"`
	// ChainStopped is set on a failed run whose failure stopped the rest
	// of its chain.
	ChainStopped bool `json:"chainStopped,omitempty"`
	// StopShared: stop every item, also ones another sequence still uses.
	// Off by default: a stop leaves those running (step status "kept").
	StopShared bool `json:"stopShared,omitempty"`
	// Trigger: "manual", or "auto: <container> went down / came back up".
	Trigger string `json:"trigger,omitempty"`
	// runStartedAt is when the whole run began; StartedAt restarts with
	// each phase of a restart. stopSteps keeps the stop half of a restart
	// for the run history. cascade marks an automatic dependents-only run.
	runStartedAt time.Time
	stopSteps    []SeqStepState
	cascade      bool
	// chainPolicy is the sequence's OnChainFailure when the run began.
	chainPolicy string
}

// SeqStepState is the runtime state of a single step
type SeqStepState struct {
	Container string  `json:"container"`
	Stage     int     `json:"stage"` // 0-based stage index in the run's sequence; a cascade run counts from its first dependent stage
	Required  bool    `json:"required"` // the item is Critical
	Status    string  `json:"status"` // waiting, starting, stopping, delaying, done, failed, skipped, kept
	Elapsed   float64 `json:"elapsed,omitempty"`
	Log       string  `json:"log,omitempty"`
}

// SeqEvent is the SSE payload for sequence updates
type SeqEvent struct {
	Type string       `json:"type"` // seq-update, seq-complete, seq-failed, seq-aborted, seq-queue
	Data SeqExecution `json:"data"`
	// Queue is set on seq-queue events only: the runs waiting to start.
	Queue []QueuedRun `json:"queue,omitempty"`
}

// QueuedRun is a manual run that waits for the current run to finish.
// The queue lives in memory only: a constat restart empties it.
type QueuedRun struct {
	ID         string    `json:"id"`
	SequenceID string    `json:"sequenceId"`
	Mode       string    `json:"mode"` // start, stop, restart
	QueuedAt   time.Time `json:"queuedAt"`
	ChainID    string    `json:"chainId,omitempty"` // set for runs of a chain run
	StopShared bool      `json:"stopShared,omitempty"`
	// TriggerContainer is set for a queued automatic reaction: the
	// critical container whose going down or coming back started it.
	TriggerContainer string `json:"triggerContainer,omitempty"`
	Trigger          string `json:"trigger,omitempty"`
}

// maxQueuedRuns caps the queue; more than this is a mistake, not a plan.
const maxQueuedRuns = 20

// seqDocker is the part of the Docker client the executor uses, so tests can
// run sequences against a fake.
type seqDocker interface {
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
}

// SequenceExecutor manages sequences: CRUD, execution, and SSE broadcasting
type SequenceExecutor struct {
	mu          sync.RWMutex
	docker      seqDocker
	sequences   []Sequence
	execution   *SeqExecution
	cancelExec  context.CancelFunc
	queue       []QueuedRun // manual runs waiting for the current one; guarded by mu
	queueSeq    int         // counter for QueuedRun IDs; guarded by mu
	chainSeq    int         // counter for chain run IDs; guarded by mu
	// draining is set when a run has finished and the queue is about to
	// start its next run. Counts as busy, so nothing jumps the queue in
	// between. Guarded by mu.
	draining bool
	// held is set while containers are being updated. Runs wait in the queue.
	held bool
	// runs is the finished-run history per sequence, newest first.
	// Guarded by mu; saved with the sequences.
	runs        map[string][]SeqRunRecord
	subscribers map[chan SeqEvent]struct{}
	subMu       sync.Mutex
	saveCh      chan struct{} // debounced save channel; never closed
	done        chan struct{} // closed by Close(); stops saveLoop and makes requestSave a no-op
	loopDone    chan struct{} // closed when saveLoop has exited
	closeOnce   sync.Once     // guards close(done) against double-close
	// Auto-restart wiring. WireRestartManager populates these and starts
	// the event loop that drives OnRequiredFailure/OnRequiredRecovery
	// reactions. Both are nil until WireRestartManager is called, so the
	// executor keeps working in tests + headless contexts.
	restartManager *RestartManager
	// notifier sends the message for a finished run when the sequence
	// asks for one. Nil in tests unless a test sets it.
	notifier func(Sequence, SeqRunRecord)
	// events is the shared EventBuffer the executor emits sequence-run
	// lifecycle + per-step events into. Set during WireRestartManager so
	// they appear in the same Events feed as Docker state events. Nil in
	// tests / headless contexts; emit helpers no-op when nil.
	events *EventBuffer
	// failureSeenAt[name] records when we last fired (or accepted) a
	// failure for the named container. The recovery trigger fires only
	// when a started/recovered event follows a recorded failure, so
	// stray started-events on boot don't fire the trigger.
	//
	// pendingFailure[name] is set when a state/died or state/stopped
	// event arrives. We start a debounce timer; if a state/started
	// arrives before it fires, we cancel — manual restarts (docker
	// restart, constat UI, watchtower update) cycle through stopped→
	// started inside this window and should NOT trigger the sequence.
	// Sustained failures (container is gone for >debounce) DO fire.
	failureMu       sync.Mutex
	failureSeenAt   map[string]time.Time
	pendingFailure  map[string]*time.Timer
}

// stateDebounceWindow is how long we wait after a state/died or
// state/stopped before treating it as a sustained failure. Tuned to
// cover typical manual-restart durations (UI Restart button, docker
// restart, watchtower update) so they don't cascade-stop dependents.
const stateDebounceWindow = 30 * time.Second

// waitHealthy* control the "Wait healthy" gate. We never bound the
// "starting" phase by wallclock — Docker already does that via the
// healthcheck's start_period + retries × interval. We only act when
// Docker itself flips state to "unhealthy", and then only after
// unhealthyGrace, so constat's own auto-restart manager (or any other
// external recovery) gets a chance to recycle the container without
// the sequence aborting underneath it. maxWait is defence-in-depth
// against a misconfigured healthcheck or a pathological restart loop.
const (
	waitHealthyUnhealthyGrace = 90 * time.Second
	waitHealthyMaxWait        = 10 * time.Minute
)

// NewSequenceExecutor creates and initializes a sequence executor
func NewSequenceExecutor(docker *client.Client) *SequenceExecutor {
	return newSequenceExecutor(docker)
}

func newSequenceExecutor(docker seqDocker) *SequenceExecutor {
	se := &SequenceExecutor{
		docker:         docker,
		sequences:      []Sequence{},
		subscribers:    make(map[chan SeqEvent]struct{}),
		saveCh:         make(chan struct{}, 1),
		done:           make(chan struct{}),
		loopDone:       make(chan struct{}),
		failureSeenAt:  make(map[string]time.Time),
		pendingFailure: make(map[string]*time.Timer),
	}
	se.loadFromDisk()
	se.loadRuns()
	go se.saveLoop()
	return se
}

// saveLoop serializes all disk writes through a single goroutine. It exits
// when done is closed; Close then writes the final state itself.
func (se *SequenceExecutor) saveLoop() {
	defer close(se.loopDone)
	for {
		select {
		case <-se.done:
			return
		case <-se.saveCh:
			se.doSaveToDisk()
		}
	}
}

// requestSave signals the save loop (non-blocking, coalesces rapid saves).
// saveCh is never closed, so a send can't panic; after Close() the loop is
// gone and the buffered signal is simply dropped (Close already wrote the
// final state).
func (se *SequenceExecutor) requestSave() {
	select {
	case <-se.done:
		return // shut down
	case se.saveCh <- struct{}{}:
	default:
		// save already pending
	}
}

// Close stops the save loop and does a final flush to disk. Idempotent via
// sync.Once: main.go calls this during shutdown; tests may call it again
// during cleanup.
//
// It waits for saveLoop to exit before the final write, so two writers never
// race on the temp file. (An earlier version closed saveCh here, which could
// panic a concurrent requestSave with send-on-closed-channel.)
func (se *SequenceExecutor) Close() {
	se.closeOnce.Do(func() {
		close(se.done)
		<-se.loopDone
		se.doSaveToDisk()
		// Stop any pending-failure timers so they don't fire after
		// shutdown and reach a half-torn-down executor.
		se.failureMu.Lock()
		for name, t := range se.pendingFailure {
			t.Stop()
			delete(se.pendingFailure, name)
		}
		se.failureMu.Unlock()
	})
}

// WireRestartManager connects the auto-restart manager to this executor.
// After wiring, the executor consumes auto-restart-recovered /
// auto-restart-exhausted events from `eb` and dispatches sequence
// reactions per OnRequiredFailure / OnRequiredRecovery, and calls
// rm.Suppress before its own start/stop work to prevent self-trigger.
//
// Safe to call once during boot; further calls overwrite the previous
// wiring (the previous goroutine drains and exits when `done` closes).
func (se *SequenceExecutor) WireRestartManager(rm *RestartManager, eb *EventBuffer) {
	se.mu.Lock()
	se.restartManager = rm
	se.events = eb
	se.mu.Unlock()
	if eb == nil || rm == nil {
		return
	}
	ch := eb.Subscribe()
	go se.restartEventLoop(ch)
}

// restartEventLoop reads auto-restart + lifecycle events from the
// EventBuffer and dispatches sequence reactions. Exits when the executor
// is Closed.
//
// Recovery cascade fires on ANY down→up transition of a Required
// container, regardless of cause: docker restart, the Restart button,
// the auto-restart manager, watchtower, Unraid Apply, restart-policy
// after a graceful exit. The state path is the canonical source —
// whenever the container went through state/died, state/stopped, or
// the high-level Docker state/restarted action and then comes back
// (state/started), we fire. The 30-second debounce timer no longer
// suppresses the recovery trigger: it only delays the FAILURE trigger,
// distinguishing "sustained outage" from "quick blip".
//
// Failure cascade fires when a Required has been down continuously for
// at least 30 seconds (state path debounce timer), OR immediately when
// the auto-restart manager gives up after MaxRestarts attempts
// (auto-restart-exhausted event from the manager — already confirmed).
//
// Suppressed containers (mid-sequence run, etc.) have all triggers
// ignored entirely.
//
// Note: auto-restart-recovered events are emitted by the manager but do
// NOT directly drive a cascade — the state events that the manager's
// own ContainerRestart triggers (die, restarted, started) already fire
// the recovery cascade via the state path. Letting auto-restart-recovered
// fire it again would double-cascade if its timing slipped past the
// state-path-driven cascade.
func (se *SequenceExecutor) restartEventLoop(ch chan Event) {
	// Unsubscribe on exit so the EventBuffer drops our channel from its
	// subscriber map. Without this, every Wire-call would leak one slot
	// (the goroutine would die at Close but the channel stays registered
	// and Add() keeps trying to send into it via select-default).
	defer func() {
		if se.events != nil {
			se.events.Unsubscribe(ch)
		}
	}()
	for {
		select {
		case <-se.done:
			return
		case e := <-ch:
			switch e.Type {
			case "restart":
				if e.Action == "auto-restart-exhausted" {
					// The manager stops the container as it gives up, and
					// that stop arms the debounce timer too. Drop the
					// timer: this reaction is the one for this failure.
					se.dropPendingFailure(e.Container)
					// With a zero debounce that stop may already have
					// fired the reaction (or its timer is firing right
					// now); then this is the same failure. Claiming
					// records the failure so a later manual start fires
					// the recovery trigger via the state path, and
					// further down events don't fire it again.
					if !se.claimFailure(e.Container) {
						continue
					}
					se.dispatchTrigger(e.Container, "failure")
				}
			case "state":
				if !se.hasRequiredMatch(e.Container) {
					continue
				}
				if se.isSuppressed(e.Container) {
					// A sequence run is handling it. When it comes up,
					// forget any earlier failure, so the next real one
					// is noticed.
					if e.Action == "started" {
						se.dropPendingFailure(e.Container)
						se.clearFailure(e.Container)
					}
					continue
				}
				switch e.Action {
				case "died", "stopped", "restarted":
					// The failure reaction for this outage already ran
					// (debounce fired, or auto-restart gave up): wait for
					// the container to come back before arming again.
					if se.failureRecorded(e.Container) {
						continue
					}
					// Arm the failure debounce timer. If state/started
					// arrives within stateDebounceWindow we cancel it
					// (and fire recovery instead — see below). If not,
					// the timer fires and dispatches the failure cascade.
					// state/restarted is Docker's high-level restart
					// action — covers graceful (exit-0) restart-policy
					// recoveries that don't emit state/died.
					se.armPendingFailure(e.Container)
				case "started":
					// Recovery cascade fires whenever the container is
					// coming back up after going down. cancelPendingFailure
					// catches the quick-restart case (timer was armed,
					// we're inside the debounce window). recoveryTriggerArmed
					// catches the post-failure case (timer already fired,
					// failure cascade already dispatched, marker armed
					// for up to 30 minutes). Always evaluate both so the
					// armed marker is consumed even when the timer was
					// also active.
					cancelled := se.cancelPendingFailure(e.Container)
					armed := se.recoveryTriggerArmed(e.Container)
					if cancelled || armed {
						se.dispatchTrigger(e.Container, "recovery")
					}
				}
			}
		}
	}
}

// hasRequiredMatch reports whether `name` is a Required step in any
// saved sequence that has at least one trigger configured. Used as an
// early filter in the state-event path so we don't burn timer slots on
// containers nobody's watching.
func (se *SequenceExecutor) hasRequiredMatch(name string) bool {
	se.mu.RLock()
	defer se.mu.RUnlock()
	for i := range se.sequences {
		s := &se.sequences[i]
		if s.OnRequiredFailure == "" && s.OnRequiredRecovery == "" {
			continue
		}
		if _, _, ok := findCritical(s, name); ok {
			return true
		}
	}
	return false
}

// armPendingFailure starts (or refreshes) the debounce timer for `name`.
// If the timer fires without being cancelled, the failure is treated as
// sustained: we mark it and dispatch the trigger.
//
// The debounce duration comes from the matching sequence's
// OnRequiredFailureDelaySeconds. If multiple sequences have this
// container as Required + cascade-stop configured with different
// debounce values, the SHORTEST wins — the more-aggressive sequence
// fires first, the others would fire later via their own pendingFailure
// armed-at the next state event. (For the v1 single-timer model we
// accept this minor edge case rather than per-(container, seq) timers.)
func (se *SequenceExecutor) armPendingFailure(name string) {
	delay := se.failureDebounceFor(name)
	se.failureMu.Lock()
	if existing, ok := se.pendingFailure[name]; ok {
		existing.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		se.failureMu.Lock()
		if se.pendingFailure[name] == timer {
			delete(se.pendingFailure, name)
		}
		// Another path (auto-restart gave up) may have claimed this
		// failure between the timer firing and taking the lock.
		_, claimed := se.failureSeenAt[name]
		if !claimed {
			se.failureSeenAt[name] = time.Now()
		}
		se.failureMu.Unlock()
		if !claimed {
			se.dispatchTrigger(name, "failure")
		}
	})
	se.pendingFailure[name] = timer
	se.failureMu.Unlock()
}

// failureDebounceFor returns the failure-cascade debounce window to use
// for events on `container`. Walks all sequences with this container as
// a Required step and OnRequiredFailure == "stop", returning the shortest
// configured delay. nil OnRequiredFailureDelaySeconds defaults to
// stateDebounceWindow (30s); 0 means fire immediately.
func (se *SequenceExecutor) failureDebounceFor(container string) time.Duration {
	se.mu.RLock()
	defer se.mu.RUnlock()
	shortest := stateDebounceWindow
	found := false
	for i := range se.sequences {
		s := &se.sequences[i]
		if s.OnRequiredFailure != "stop" {
			continue
		}
		if _, _, ok := findCritical(s, container); !ok {
			continue
		}
		d := stateDebounceWindow
		if s.OnRequiredFailureDelaySeconds != nil {
			d = time.Duration(*s.OnRequiredFailureDelaySeconds) * time.Second
		}
		if !found || d < shortest {
			shortest = d
			found = true
		}
	}
	return shortest
}

// cancelPendingFailure stops a pending-failure timer if one is armed for
// `name`. Returns true if a timer was active and was stopped — caller
// uses that to decide whether the started-event was part of a manual
// restart (true) or a recovery from a confirmed failure (false).
func (se *SequenceExecutor) cancelPendingFailure(name string) bool {
	se.failureMu.Lock()
	defer se.failureMu.Unlock()
	timer, ok := se.pendingFailure[name]
	if !ok {
		return false
	}
	stopped := timer.Stop()
	delete(se.pendingFailure, name)
	// Stop returns false if the timer already fired; in that case the
	// failure has been dispatched and this started-event genuinely
	// represents a recovery — let the caller fall through.
	return stopped
}

// dropPendingFailure stops a pending-failure timer without firing it.
func (se *SequenceExecutor) dropPendingFailure(name string) {
	se.cancelPendingFailure(name)
}

// failureRecorded reports whether a failure reaction already ran for the
// current outage of name.
func (se *SequenceExecutor) failureRecorded(name string) bool {
	se.failureMu.Lock()
	defer se.failureMu.Unlock()
	_, ok := se.failureSeenAt[name]
	return ok
}

// clearFailure forgets a recorded failure.
func (se *SequenceExecutor) clearFailure(name string) {
	se.failureMu.Lock()
	defer se.failureMu.Unlock()
	delete(se.failureSeenAt, name)
}

// claimFailure records a failure for name unless one is already
// recorded, in a single locked step. It returns true when the caller
// owns the failure reaction, so two paths noticing the same outage at
// the same moment cannot both dispatch it.
func (se *SequenceExecutor) claimFailure(name string) bool {
	se.failureMu.Lock()
	defer se.failureMu.Unlock()
	if _, ok := se.failureSeenAt[name]; ok {
		return false
	}
	se.failureSeenAt[name] = time.Now()
	return true
}

// recoveryTriggerArmed reports whether a recent failure was recorded for
// this container. Returns true (and clears the record) if so. Stale
// failures older than 30 min are dropped — if a container has been
// failing for that long without recovery, the user is unlikely to want
// the trigger to fire when it eventually comes back.
func (se *SequenceExecutor) recoveryTriggerArmed(name string) bool {
	se.failureMu.Lock()
	defer se.failureMu.Unlock()
	t, ok := se.failureSeenAt[name]
	if !ok {
		return false
	}
	delete(se.failureSeenAt, name)
	return time.Since(t) < 30*time.Minute
}

// isSuppressed wraps the optional restartManager.IsSuppressed query so
// the dispatcher works in tests / headless contexts where no manager is
// wired.
func (se *SequenceExecutor) isSuppressed(name string) bool {
	se.mu.RLock()
	rm := se.restartManager
	se.mu.RUnlock()
	if rm == nil {
		return false
	}
	return rm.IsSuppressed(name)
}

// dispatchTrigger walks all saved sequences. For each one that lists
// `container` as a Required step AND has the relevant trigger
// configured, it fires the cascade scoped to steps that come AFTER that
// Required step. Steps before the Required are not touched — they were
// already running independently of the Required dependency, by design.
func (se *SequenceExecutor) dispatchTrigger(container, kind string) {
	se.mu.RLock()
	type match struct {
		id     string
		action string
	}
	var matches []match
	for i := range se.sequences {
		s := &se.sequences[i]
		var reaction string
		switch kind {
		case "failure":
			reaction = s.OnRequiredFailure
		case "recovery":
			reaction = s.OnRequiredRecovery
		}
		if reaction == "" || reaction == "none" {
			continue
		}
		if _, _, ok := findCritical(s, container); ok {
			matches = append(matches, match{id: s.ID, action: reaction})
		}
	}
	se.mu.RUnlock()

	trigger := "auto: " + container + " went down"
	if kind == "recovery" {
		trigger = "auto: " + container + " came back up"
	}
	for _, m := range matches {
		err := se.cascadeFromRequired(m.id, container, m.action, trigger)
		if errors.Is(err, errCascadeQueued) {
			log.Printf("SequenceExecutor: cascade %s for sequence %q (%s of %q) queued behind the current run", m.action, m.id, kind, container)
		} else if err != nil {
			log.Printf("SequenceExecutor: cascade %s for sequence %q triggered by %s of %q failed: %v", m.action, m.id, kind, container, err)
		} else {
			log.Printf("SequenceExecutor: cascade %s for sequence %q triggered by %s of %q", m.action, m.id, kind, container)
		}
	}
}

// CascadeFromRequired runs the trigger reaction scoped to the stages AFTER
// the stage that holds the matching Critical item. Mode:
//   - "stop": stop the dependents, last stage first.
//   - "restart": stop the dependents (in case some are still running),
//     then if the Critical item has Ready "healthy", wait for it to be
//     healthy, apply its extra wait, and start the dependents stage by
//     stage. A recovery cascade honours the same contract a normal start
//     does.
//
// The Critical item's own stage and every earlier stage are never touched:
// they don't depend on it. Items marked RunAnyway are left out too: they
// were declared independent of earlier failures.
func (se *SequenceExecutor) CascadeFromRequired(seqID, containerName, mode string) error {
	return se.cascadeFromRequired(seqID, containerName, mode, "auto: "+containerName)
}

// cascadeFromRequired is CascadeFromRequired with the trigger text for the
// run history.
//
// When another run is going the reaction is queued (errCascadeQueued) and
// runs after it, unless it is no longer needed by then.
func (se *SequenceExecutor) cascadeFromRequired(seqID, containerName, mode, trigger string) error {
	se.mu.Lock()
	seq := se.findLocked(seqID)
	if seq == nil {
		se.mu.Unlock()
		return ErrSeqNotFound
	}
	if _, _, ok := findCritical(seq, containerName); !ok {
		se.mu.Unlock()
		return fmt.Errorf("container %q is not a critical step in sequence %q", containerName, seqID)
	}
	if se.busyLocked() {
		err := se.enqueueCascadeLocked(seqID, containerName, mode, trigger)
		q := se.queueCopyLocked()
		se.mu.Unlock()
		if err != nil {
			return err
		}
		se.broadcast(SeqEvent{Type: "seq-queue", Queue: q})
		return errCascadeQueued
	}
	_, err := se.beginCascadeLocked(*seq, containerName, mode, trigger, false)
	se.mu.Unlock()
	return err
}

// beginCascadeLocked starts a cascade run. Reports false when there is
// nothing after the critical item to run. queued marks a run that waited
// in the queue: it first checks that it is still needed. Caller holds
// se.mu and has checked that nothing is running.
func (se *SequenceExecutor) beginCascadeLocked(seqVal Sequence, containerName, mode, trigger string, queued bool) (bool, error) {
	seq := &seqVal
	critIdx, critItem, ok := findCritical(seq, containerName)
	if !ok {
		return false, fmt.Errorf("container %q is not a critical step in sequence %q", containerName, seq.ID)
	}
	requiredWaitHealthy := critItem.Ready == readyHealthy
	requiredDelay := critItem.ExtraWaitSeconds

	// Sub-sequence of the dependents only. Fresh slices, so the saved
	// sequence is never aliased.
	sub := se.deepCopySequence(*seq)
	sub.Stages = nil
	for _, st := range seq.Stages[critIdx+1:] {
		var items []StageItem
		for _, it := range st.Items {
			if !it.RunAnyway {
				items = append(items, it)
			}
		}
		if len(items) > 0 {
			sub.Stages = append(sub.Stages, Stage{Items: items})
		}
	}

	if len(sub.Stages) == 0 {
		log.Printf("SequenceExecutor: cascade %s for %q in sequence %q is a no-op (no dependent steps)", mode, containerName, seq.ID)
		return false, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	se.cancelExec = cancel

	phase := ""
	if mode == "restart" {
		phase = "stopping"
	}
	se.execution = se.initExecution(sub, mode, phase)
	se.execution.Trigger = trigger
	se.execution.cascade = true

	// Suppress only the dependents (sub.Stages), NOT the Critical item.
	//
	// We need the Required step's natural lifecycle events (state/started
	// after a sustained outage, manager-driven restart, manual user
	// intervention, etc.) to flow through to the state path so the
	// recovery cascade can fire. Suppressing the Required step would
	// silently drop those events for the entire suppress window and break
	// the "Required came back up → restart dependents" trigger entirely.
	//
	// The dependents DO need suppression: their own stop/start events
	// from this cascade's work shouldn't loop back through the state path
	// and trigger nested cascades. Defense in depth — most dependents are
	// not Required steps anyway, but a sequence could chain multiple
	// auto-trigger-enabled sequences via shared containers.
	//
	// Letting the Required stay un-suppressed is also useful during the
	// cascade-restart's WaitHealthy gate: if the Required goes unhealthy
	// again mid-wait, the auto-restart manager can keep trying to
	// recover it (suppress would block OnUnhealthy from acting).
	go func() {
		se.suppressStepsForRun(sub)
		se.runCascade(ctx, sub, containerName, requiredWaitHealthy, requiredDelay, mode, queued)
	}()
	return true, nil
}

// enqueueCascadeLocked queues an automatic reaction. The same reaction for
// the same sequence and container is queued once. Caller holds se.mu.
func (se *SequenceExecutor) enqueueCascadeLocked(seqID, containerName, mode, trigger string) error {
	for _, q := range se.queue {
		if q.SequenceID == seqID && q.Mode == mode && q.TriggerContainer == containerName {
			return ErrAlreadyQueued
		}
	}
	if len(se.queue) >= maxQueuedRuns {
		return ErrQueueFull
	}
	se.queueSeq++
	se.queue = append(se.queue, QueuedRun{
		ID:               fmt.Sprintf("q%d", se.queueSeq),
		SequenceID:       seqID,
		Mode:             mode,
		QueuedAt:         time.Now().UTC(),
		TriggerContainer: containerName,
		Trigger:          trigger,
	})
	return nil
}

// runCascade is the goroutine entry point for CascadeFromRequired.
// requiredDelay is the Required step's DelaySeconds — applied between
// the WaitHealthy gate and the dependent-start phase so externally-
// triggered restarts (e.g., a backup script restarting a container
// outside constat) get the same post-start grace window as a manual
// sequence Run does.
func (se *SequenceExecutor) runCascade(ctx context.Context, sub Sequence, requiredName string, waitForReady bool, requiredDelay int, mode string, queued bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("SequenceExecutor: panic in cascade: %v", r)
			se.finishExecution("failed", "seq-failed", fmt.Sprintf("internal error: %v", r))
		}
	}()
	se.emitSeqEvent("sequence", "started", sub.Name, "cascade-"+mode+" (trigger: "+requiredName+")")

	idMap, err := se.resolveAllContainerIDs(ctx)
	if err != nil {
		se.finishExecution("failed", "seq-failed", err.Error())
		return
	}

	// A reaction that waited in the queue may be out of date: the
	// container came back up before a stop could run, or went down again
	// before a restart could.
	if queued {
		if reason := se.cascadeStale(ctx, idMap, requiredName, mode); reason != "" {
			se.mu.Lock()
			for i := range se.execution.Steps {
				se.execution.Steps[i].Status = "skipped"
				se.execution.Steps[i].Log = reason
			}
			se.mu.Unlock()
			se.emitSeqEvent("sequence", "skipped", sub.Name, reason)
			se.finishExecution("complete", "seq-complete", "")
			return
		}
	}

	switch mode {
	case "stop":
		if se.executeStopSteps(ctx, sub, idMap) {
			se.finishExecution("complete", "seq-complete", "")
		}
	case "restart":
		// Phase 1: stop the dependents (no-op for ones already stopped).
		if !se.executeStopSteps(ctx, sub, idMap) {
			return // already finalized as failed/aborted
		}

		// Phase 2a: wait for the Required step to be ready, if the user
		// set Wait healthy on it. Same contract as a normal sequence
		// start — Required + Wait healthy means "nothing after this
		// runs until it's healthy".
		if waitForReady {
			// Surface the wait phase to the UI — without this update,
			// the live progress bar shows the post-Phase-1 state for
			// up to 2 minutes while we silently poll Docker. Frontend
			// renders "Waiting for <required> to be healthy..." when
			// it sees this Phase value.
			se.mu.Lock()
			if se.execution != nil {
				se.execution.Phase = "waiting-healthy"
			}
			se.mu.Unlock()
			se.broadcastUpdate()
			se.emitSeqEvent("sequence", "waiting-healthy", requiredName, "")

			if requiredID, ok := idMap[requiredName]; ok {
				if err := se.waitForHealthy(ctx, requiredID, waitHealthyUnhealthyGrace, waitHealthyMaxWait); err != nil {
					se.finishExecution("failed", "seq-failed", fmt.Sprintf("required %q never became healthy: %v", requiredName, err))
					return
				}
			} else {
				log.Printf("SequenceExecutor: cascade restart could not resolve required %q for healthy gate; proceeding without wait", requiredName)
			}
		}

		// Phase 2b: apply the Required step's configured Delay before
		// starting dependents. Mirrors the normal sequence Run contract
		// where Delay sits between the Required step's "done" state and
		// the next group's start — without this, externally-triggered
		// restarts (e.g., a backup script that docker-restarts the
		// Required outside constat) would skip the wait the user
		// configured on the Required step.
		if requiredDelay > 0 {
			// Surface the wait to the UI. The Phase value carries the
			// total duration; PhaseStartedAt anchors the live countdown.
			// Frontend uses both to render "Required step's Delay —
			// Xs remaining (of Ns)" in the live progress text.
			se.mu.Lock()
			if se.execution != nil {
				se.execution.Phase = fmt.Sprintf("waiting-required-delay-%d", requiredDelay)
				se.execution.PhaseStartedAt = time.Now().UTC()
			}
			se.mu.Unlock()
			se.broadcastUpdate()
			se.emitSeqEvent("sequence", "delaying", requiredName, fmt.Sprintf("Required step's Delay (%ds)", requiredDelay))
			log.Printf("SequenceExecutor: cascade restart applying %ds Required-step Delay on %q before starting dependents", requiredDelay, requiredName)
			select {
			case <-ctx.Done():
				se.finishExecution("aborted", "seq-aborted", "")
				return
			case <-time.After(time.Duration(requiredDelay) * time.Second):
			}
		}

		// Re-resolve IDs after the wait; some dependents may have
		// changed state during the gate.
		idMap, err = se.resolveAllContainerIDs(ctx)
		if err != nil {
			se.finishExecution("failed", "seq-failed", err.Error())
			return
		}

		// Phase 3: start the dependents in forward order.
		se.mu.Lock()
		se.execution = se.initExecution(sub, "restart", "starting")
		se.mu.Unlock()
		se.broadcastUpdate()

		if se.executeStartSteps(ctx, sub, idMap) {
			se.finishExecution("complete", "seq-complete", "")
		}
	}
}

// cascadeStale returns why a queued reaction is no longer needed, or "".
// A stop reaction (the container went down) is stale once it runs again;
// a restart reaction (it came back up) is stale once it is down again.
func (se *SequenceExecutor) cascadeStale(ctx context.Context, idMap map[string]string, name, mode string) string {
	id, ok := idMap[name]
	running := false
	if ok {
		inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		info, err := se.docker.ContainerInspect(inspectCtx, id)
		cancel()
		if err != nil {
			return "" // can't tell: run the reaction as planned
		}
		running = info.ContainerJSONBase != nil && info.State != nil && info.State.Running
	}
	if mode == "stop" && running {
		return "Not needed any more: " + name + " is running again"
	}
	if mode == "restart" && !running {
		return "Not needed any more: " + name + " is down again"
	}
	return ""
}

// suppressStepsForRun mutes the auto-restart manager for every container
// in `seq` so the sequence's own stops/starts do not feed the manager
// their unhealthy/healthy churn (which would otherwise loop us back
// through restartEventLoop). Suppression length is generous (10 min);
// the manager naturally resumes once the window expires.
func (se *SequenceExecutor) suppressStepsForRun(seq Sequence) {
	se.mu.RLock()
	rm := se.restartManager
	se.mu.RUnlock()
	if rm == nil {
		return
	}
	for _, it := range flattenStages(seq.Stages) {
		rm.Suppress(it.Container, 10*time.Minute)
	}
}

// --- CRUD ---

// List returns all saved sequences
func (se *SequenceExecutor) List() []Sequence {
	se.mu.RLock()
	defer se.mu.RUnlock()
	return se.copySequences()
}

// Get returns a sequence by ID
func (se *SequenceExecutor) Get(id string) (*Sequence, bool) {
	se.mu.RLock()
	defer se.mu.RUnlock()
	for i := range se.sequences {
		if se.sequences[i].ID == id {
			s := se.deepCopySequence(se.sequences[i])
			return &s, true
		}
	}
	return nil, false
}

// Create adds a new sequence and persists
func (se *SequenceExecutor) Create(seq Sequence) (Sequence, error) {
	if err := se.validateSequence(&seq); err != nil {
		return Sequence{}, err
	}
	se.mu.Lock()
	seq.ID = se.generateSeqID(seq.Name)
	if err := se.checkChainLocked(seq.ID, seq.ThenStart); err != nil {
		se.mu.Unlock()
		return Sequence{}, err
	}
	se.sequences = append(se.sequences, seq)
	se.mu.Unlock()
	se.requestSave()
	return seq, nil
}

// Update modifies an existing sequence and persists
func (se *SequenceExecutor) Update(id string, seq Sequence) (Sequence, error) {
	if err := se.validateSequence(&seq); err != nil {
		return Sequence{}, err
	}
	se.mu.Lock()
	defer se.mu.Unlock()
	for i := range se.sequences {
		if se.sequences[i].ID == id {
			if err := se.checkChainLocked(id, seq.ThenStart); err != nil {
				return Sequence{}, err
			}
			seq.ID = id
			seq.LastRun = se.sequences[i].LastRun
			seq.LastResult = se.sequences[i].LastResult
			se.sequences[i] = seq
			se.requestSave()
			return seq, nil
		}
	}
	return Sequence{}, ErrSeqNotFound
}

// Delete removes a sequence by ID
func (se *SequenceExecutor) Delete(id string) error {
	se.mu.Lock()
	for i := range se.sequences {
		if se.sequences[i].ID == id {
			se.sequences = append(se.sequences[:i], se.sequences[i+1:]...)
			delete(se.runs, id)
			for j := range se.sequences {
				if se.sequences[j].ThenStart == id {
					se.sequences[j].ThenStart = ""
				}
			}
			se.requestSave()
			kept := se.queue[:0:0]
			for _, q := range se.queue {
				if q.SequenceID != id {
					kept = append(kept, q)
				}
			}
			changed := len(kept) != len(se.queue)
			se.queue = kept
			q := se.queueCopyLocked()
			se.mu.Unlock()
			if changed {
				se.broadcast(SeqEvent{Type: "seq-queue", Queue: q})
			}
			return nil
		}
	}
	se.mu.Unlock()
	return ErrSeqNotFound
}

// --- Validation ---

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func (se *SequenceExecutor) validateSequence(seq *Sequence) error {
	seq.Name = strings.TrimSpace(seq.Name)
	if seq.Name == "" {
		return fmt.Errorf("name is required")
	}
	if len(seq.Name) > 100 {
		return fmt.Errorf("name too long (max 100 characters)")
	}
	seq.Description = strings.TrimSpace(seq.Description)
	if len(seq.Description) > 500 {
		return fmt.Errorf("description too long (max 500 characters)")
	}
	seq.ThenStart = strings.TrimSpace(seq.ThenStart)
	switch seq.OnChainFailure {
	case chainFailStop, "stop":
		seq.OnChainFailure = chainFailStop
		seq.ChainRetries, seq.ChainRetryDelaySeconds = 0, 0
	case chainFailContinue:
		seq.ChainRetries, seq.ChainRetryDelaySeconds = 0, 0
	case chainFailRetry:
		if seq.ChainRetries == 0 {
			seq.ChainRetries = defaultChainRetries
		}
		if seq.ChainRetries < 1 || seq.ChainRetries > maxChainRetries {
			return fmt.Errorf("retries must be 1-%d", maxChainRetries)
		}
		if seq.ChainRetryDelaySeconds < 0 || seq.ChainRetryDelaySeconds > maxChainRetryDelay {
			return fmt.Errorf("wait between tries must be 0-%d seconds", maxChainRetryDelay)
		}
	default:
		return fmt.Errorf("onChainFailure must be 'stop', 'continue' or 'retry'")
	}
	switch seq.Notify {
	case notifyNever, "never":
		seq.Notify = notifyNever
	case notifyFailure, notifyAlways:
	default:
		return fmt.Errorf("notify must be 'never', 'failure' or 'always'")
	}
	normalizeStages(seq)
	if err := validateStages(seq); err != nil {
		return err
	}
	// Normalise + whitelist the new trigger fields. Empty string is the
	// canonical "do nothing" value; we accept "none" as a synonym from the
	// UI (its dropdown emits the explicit value) and persist as "".
	switch seq.OnRequiredFailure {
	case "", "none":
		seq.OnRequiredFailure = ""
		// Drop any leftover delay value if trigger is unset — the field
		// has no meaning without the failure trigger configured.
		seq.OnRequiredFailureDelaySeconds = nil
	case "stop":
		// ok
	default:
		return fmt.Errorf("onRequiredFailure must be 'none' or 'stop'")
	}
	if seq.OnRequiredFailureDelaySeconds != nil {
		v := *seq.OnRequiredFailureDelaySeconds
		if v < 0 || v > 300 {
			return fmt.Errorf("onRequiredFailureDelaySeconds must be between 0 and 300")
		}
	}
	switch seq.OnRequiredRecovery {
	case "", "none":
		seq.OnRequiredRecovery = ""
	case "restart":
		// ok
	default:
		return fmt.Errorf("onRequiredRecovery must be 'none' or 'restart'")
	}
	return nil
}

func (se *SequenceExecutor) generateSeqID(name string) string {
	slug := slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "sequence"
	}
	// Block reserved slugs that conflict with API routes
	if reservedSlugs[slug] {
		slug = slug + "-seq"
	}
	// Check for duplicates
	base := slug
	suffix := 2
	for {
		found := false
		for _, s := range se.sequences {
			if s.ID == slug {
				found = true
				break
			}
		}
		if !found {
			return slug
		}
		slug = fmt.Sprintf("%s-%d", base, suffix)
		suffix++
	}
}

// --- Deep copy helpers ---

func (se *SequenceExecutor) deepCopySequence(s Sequence) Sequence {
	c := s
	c.Stages = copyStages(s.Stages)
	c.Steps = nil
	if s.Steps != nil {
		c.Steps = append([]SeqStep(nil), s.Steps...)
	}
	if s.OnRequiredFailureDelaySeconds != nil {
		v := *s.OnRequiredFailureDelaySeconds
		c.OnRequiredFailureDelaySeconds = &v
	}
	return c
}

func (se *SequenceExecutor) copySequences() []Sequence {
	result := make([]Sequence, len(se.sequences))
	for i, s := range se.sequences {
		result[i] = se.deepCopySequence(s)
	}
	return result
}

// --- Persistence ---

type sequencesFile struct {
	Sequences []Sequence `json:"sequences"`
}

func (se *SequenceExecutor) loadFromDisk() {
	data, err := os.ReadFile(sequencesPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("SequenceExecutor: failed to read sequences: %v", err)
		}
		return
	}
	var file sequencesFile
	if err := json.Unmarshal(data, &file); err != nil {
		log.Printf("SequenceExecutor: failed to parse sequences: %v", err)
		return
	}
	migrated := 0
	for i := range file.Sequences {
		if migrateSequence(&file.Sequences[i]) {
			migrated++
		}
	}
	if migrated > 0 {
		// Keep the v1 file, so a rollback to an older image can be undone
		// by copying it back. An existing backup is never overwritten: it
		// holds the state from the first upgrade.
		bak := sequencesPath + ".v1.bak"
		backedUp := true
		if _, err := os.Stat(bak); os.IsNotExist(err) {
			if err := os.WriteFile(bak, data, 0664); err != nil {
				log.Printf("SequenceExecutor: failed to write %s, not converting the file on disk: %v", bak, err)
				backedUp = false
			} else {
				_ = os.Chown(bak, 99, 100)
			}
		}
		if !backedUp {
			// Run on the converted sequences, but leave the v1 file alone
			// until a backup exists (the next save, e.g. an edit, still
			// writes v2).
			migrated = 0
		} else {
			log.Printf("SequenceExecutor: converted %d sequences to stages (v1 file kept as %s)", migrated, bak)
		}
	}
	se.mu.Lock()
	se.sequences = file.Sequences
	if se.sequences == nil {
		se.sequences = []Sequence{}
	}
	// Drop chain links to sequences that no longer exist (a hand-edited or
	// restored file), so a new sequence that happens to get that ID can't
	// silently join a chain.
	known := make(map[string]bool, len(se.sequences))
	for _, sq := range se.sequences {
		known[sq.ID] = true
	}
	for i := range se.sequences {
		if t := se.sequences[i].ThenStart; t != "" && (!known[t] || t == se.sequences[i].ID) {
			se.sequences[i].ThenStart = ""
		}
	}
	se.mu.Unlock()
	log.Printf("SequenceExecutor: loaded %d sequences from disk", len(se.sequences))
	if migrated > 0 {
		se.requestSave()
	}
}

func (se *SequenceExecutor) doSaveToDisk() {
	// Deep-copy under lock to avoid racing with concurrent modifications
	se.mu.RLock()
	seqs := se.copySequences()
	se.mu.RUnlock()

	file := sequencesFile{Sequences: seqs}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		log.Printf("SequenceExecutor: failed to marshal sequences: %v", err)
		return
	}

	// Atomic write: write to temp file, then rename
	tmpPath := sequencesPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0664); err != nil {
		log.Printf("SequenceExecutor: failed to write temp sequences file: %v", err)
		return
	}
	if err := os.Rename(tmpPath, sequencesPath); err != nil {
		log.Printf("SequenceExecutor: failed to rename sequences file: %v", err)
		return
	}
	if err := os.Chown(sequencesPath, 99, 100); err != nil {
		log.Printf("SequenceExecutor: failed to chown sequences file: %v", err)
	}
	se.saveRuns()
}

// --- SSE ---

// SubscribeSeq creates a channel that receives sequence events
func (se *SequenceExecutor) SubscribeSeq() chan SeqEvent {
	ch := make(chan SeqEvent, 64)
	se.subMu.Lock()
	se.subscribers[ch] = struct{}{}
	se.subMu.Unlock()
	return ch
}

// UnsubscribeSeq removes a subscriber channel
func (se *SequenceExecutor) UnsubscribeSeq(ch chan SeqEvent) {
	se.subMu.Lock()
	delete(se.subscribers, ch)
	se.subMu.Unlock()
}

func (se *SequenceExecutor) broadcast(event SeqEvent) {
	se.subMu.Lock()
	subs := make([]chan SeqEvent, 0, len(se.subscribers))
	for ch := range se.subscribers {
		subs = append(subs, ch)
	}
	se.subMu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- event:
		default:
		}
	}
}

// GetExecution returns the current execution state (nil if none)
func (se *SequenceExecutor) GetExecution() *SeqExecution {
	se.mu.RLock()
	defer se.mu.RUnlock()
	if se.execution == nil {
		return nil
	}
	exec := se.snapshotExecution()
	return &exec
}

// snapshotExecution creates a deep copy of the current execution with computed elapsed.
// Caller must hold at least se.mu.RLock.
func (se *SequenceExecutor) snapshotExecution() SeqExecution {
	exec := *se.execution
	exec.Elapsed = time.Since(se.execution.StartedAt).Seconds()
	exec.Steps = make([]SeqStepState, len(se.execution.Steps))
	copy(exec.Steps, se.execution.Steps)
	return exec
}

func (se *SequenceExecutor) broadcastUpdate() {
	se.mu.RLock()
	if se.execution == nil {
		se.mu.RUnlock()
		return
	}
	exec := se.snapshotExecution()
	se.mu.RUnlock()
	se.broadcast(SeqEvent{Type: "seq-update", Data: exec})
}

func (se *SequenceExecutor) finishExecution(status, eventType, errMsg string) {
	se.mu.Lock()
	if se.execution == nil {
		se.mu.Unlock()
		return
	}
	se.execution.Status = status
	if errMsg != "" {
		se.execution.Error = errMsg
	}
	exec := se.snapshotExecution()
	se.cancelExec = nil

	// Update lastRun/lastResult on the saved sequence
	seqName := exec.SequenceID
	for i := range se.sequences {
		if se.sequences[i].ID == exec.SequenceID {
			se.sequences[i].LastRun = time.Now().UTC().Format(time.RFC3339)
			se.sequences[i].LastResult = status
			seqName = se.sequences[i].Name
			break
		}
	}
	// A failed start in a chain run stops the rest of the chain unless the
	// sequence says "continue" ("retry" has already used its tries).
	chainStopped := false
	if status == "failed" && se.execution.ChainID != "" && se.execution.Mode == "start" {
		if se.execution.chainPolicy != chainFailContinue {
			kept := se.queue[:0:0]
			for _, q := range se.queue {
				if q.ChainID != se.execution.ChainID {
					kept = append(kept, q)
				} else {
					chainStopped = true
				}
			}
			se.queue = kept
		}
	}
	if chainStopped {
		se.execution.ChainStopped = true
		exec.ChainStopped = true
	}
	rec, recorded := se.recordRunLocked(se.execution)
	var notify func()
	if recorded && se.notifier != nil {
		if seq := se.findLocked(exec.SequenceID); seq != nil && wantsNotify(seq.Notify, status) {
			n, seqCopy := se.notifier, se.deepCopySequence(*seq)
			notify = func() { n(seqCopy, rec) }
		}
	}
	if len(se.queue) > 0 {
		se.draining = true
	}
	se.mu.Unlock()

	// Emit lifecycle event so the events feed gets a closing event
	// matching the "started" event from runExecution / runCascade. The
	// detail field carries either elapsed time or the error message.
	var lifecycleAction string
	switch status {
	case "complete":
		lifecycleAction = "completed"
	case "aborted":
		lifecycleAction = "aborted"
	default:
		lifecycleAction = "failed"
	}
	detail := fmt.Sprintf("%.1fs", exec.Elapsed)
	if errMsg != "" {
		detail = errMsg
	}
	se.emitSeqEvent("sequence", lifecycleAction, seqName, detail)

	se.broadcast(SeqEvent{Type: eventType, Data: exec})
	if chainStopped {
		se.emitSeqEvent("sequence", "chain-stopped", seqName, "the rest of the chain was not started")
		se.broadcast(SeqEvent{Type: "seq-queue", Queue: se.Queue()})
	}
	if notify != nil {
		go notify()
	}
	se.requestSave()
	se.startNextQueued()
}

// wantsNotify reports whether a run that ended with status should notify,
// given the sequence's Notify setting.
func wantsNotify(setting, status string) bool {
	if status == "aborted" {
		return false
	}
	switch setting {
	case notifyAlways:
		return true
	case notifyFailure:
		return status == "failed"
	}
	return false
}

// SetNotifier sets the function that sends run notifications.
func (se *SequenceExecutor) SetNotifier(fn func(Sequence, SeqRunRecord)) {
	se.mu.Lock()
	se.notifier = fn
	se.mu.Unlock()
}

// skipRemaining marks all waiting steps from fromIdx as skipped.
// Caller must hold se.mu.Lock().
func (se *SequenceExecutor) skipRemaining(fromIdx int) {
	for i := fromIdx; i < len(se.execution.Steps); i++ {
		if se.execution.Steps[i].Status == "waiting" {
			se.execution.Steps[i].Status = "skipped"
		}
	}
}

// --- Execution Engine ---

// StartSequence begins a start-mode execution
func (se *SequenceExecutor) StartSequence(id string) error {
	_, err := se.run(id, "start", false)
	return err
}

// StopSequence begins a stop-mode execution (reverse order)
func (se *SequenceExecutor) StopSequence(id string) error {
	_, err := se.run(id, "stop", false)
	return err
}

// RestartSequence stops then starts
func (se *SequenceExecutor) RestartSequence(id string) error {
	_, err := se.run(id, "restart", false)
	return err
}

// RunOrQueue starts a run of the given mode, or queues it when another run
// is going. Reports whether it was queued.
func (se *SequenceExecutor) RunOrQueue(id, mode string) (bool, error) {
	return se.run(id, mode, true)
}

func (se *SequenceExecutor) run(id, mode string, queueIfBusy bool) (bool, error) {
	return se.runPlan(id, mode, RunOptions{}, queueIfBusy)
}

// RunOptions are the choices a manual run request can carry.
type RunOptions struct {
	// Chain also runs the sequences chained after this one (ThenStart).
	Chain bool
	// StopShared stops items another running sequence still uses.
	StopShared bool
}

// Request starts a run, or queues it when another run is going. Reports
// whether it was queued.
func (se *SequenceExecutor) Request(id, mode string, opts RunOptions) (bool, error) {
	return se.runPlan(id, mode, opts, true)
}

// RunChainOrQueue is RunOrQueue for the sequence and the chain that
// follows it (ThenStart): forward for a start, reverse for a stop, and for
// a restart every stop in reverse, then every start in order. The first
// run starts now if nothing is running; the rest go in the queue.
func (se *SequenceExecutor) RunChainOrQueue(id, mode string) (bool, error) {
	return se.runPlan(id, mode, RunOptions{Chain: true}, true)
}

type plannedRun struct{ seqID, mode string }



// planLocked lists the runs for a request. Caller holds se.mu.
func (se *SequenceExecutor) planLocked(id, mode string, withChain bool) []plannedRun {
	chain := []string{id}
	if withChain {
		chain = se.chainLocked(id)
	}
	if len(chain) == 1 {
		return []plannedRun{{id, mode}}
	}
	var plan []plannedRun
	if mode == "stop" || mode == "restart" {
		for i := len(chain) - 1; i >= 0; i-- {
			plan = append(plan, plannedRun{chain[i], "stop"})
		}
	}
	if mode == "start" || mode == "restart" {
		for _, c := range chain {
			plan = append(plan, plannedRun{c, "start"})
		}
	}
	return plan
}

func (se *SequenceExecutor) runPlan(id, mode string, opts RunOptions, queueIfBusy bool) (bool, error) {
	se.mu.Lock()
	if se.findLocked(id) == nil {
		se.mu.Unlock()
		return false, ErrSeqNotFound
	}
	busy := se.busyLocked()
	if busy && !queueIfBusy {
		se.mu.Unlock()
		return false, ErrAlreadyRunning
	}
	plan := se.planLocked(id, mode, opts.Chain)
	chainID := ""
	if len(plan) > 1 {
		se.chainSeq++
		chainID = fmt.Sprintf("chain%d", se.chainSeq)
	}
	// A chain is about order. A run of it that is already queued is moved
	// to its place in the chain instead of being skipped, so a queued
	// "start B" can't end up before "stop B" or before the sequence B
	// depends on.
	queue := se.queue
	if len(plan) > 1 {
		inPlan := make(map[plannedRun]bool, len(plan))
		for _, p := range plan {
			inPlan[p] = true
		}
		queue = nil
		for _, q := range se.queue {
			if q.TriggerContainer != "" || !inPlan[plannedRun{q.SequenceID, q.Mode}] {
				queue = append(queue, q)
			}
		}
	}
	waiting := len(plan)
	if !busy {
		waiting--
	}
	if len(queue)+waiting > maxQueuedRuns {
		se.mu.Unlock()
		return false, ErrQueueFull
	}
	se.queue = queue
	if !busy {
		first := plan[0]
		plan = plan[1:]
		se.beginLocked(*se.findLocked(first.seqID), first.mode, chainID, opts.StopShared)
	}
	if len(plan) == 0 {
		se.mu.Unlock()
		return false, nil
	}
	added := 0
	for _, p := range plan {
		if err := se.enqueueLocked(p.seqID, p.mode, chainID, opts.StopShared); err == nil {
			added++
		}
	}
	q := se.queueCopyLocked()
	se.mu.Unlock()
	if busy && added == 0 {
		return false, ErrAlreadyQueued
	}
	se.broadcast(SeqEvent{Type: "seq-queue", Queue: q})
	return busy, nil
}

// chainLocked returns id followed by the sequences its ThenStart chain
// leads to. Stops at a missing sequence or at one already in the list.
// Caller holds se.mu.
func (se *SequenceExecutor) chainLocked(id string) []string {
	out := []string{id}
	seen := map[string]bool{id: true}
	cur := se.findLocked(id)
	for cur != nil && cur.ThenStart != "" && !seen[cur.ThenStart] {
		next := se.findLocked(cur.ThenStart)
		if next == nil {
			break
		}
		seen[next.ID] = true
		out = append(out, next.ID)
		cur = next
	}
	return out
}

// checkChainLocked checks that id may point to then: it exists and the
// chain from then never comes back to id. Caller holds se.mu.
func (se *SequenceExecutor) checkChainLocked(id, then string) error {
	if then == "" {
		return nil
	}
	if then == id {
		return ErrChainLoop
	}
	if se.findLocked(then) == nil {
		return ErrChainTarget
	}
	for _, c := range se.chainLocked(then) {
		if c == id {
			return ErrChainLoop
		}
	}
	return nil
}

// busyLocked reports whether a run is going or the queue is about to start
// one. Caller holds se.mu.
func (se *SequenceExecutor) busyLocked() bool {
	return se.held || se.draining || (se.execution != nil && se.execution.Status == "running")
}

// TryHold keeps new runs waiting in the queue until ReleaseHold. It reports
// false when a run is going, and holds nothing then.
func (se *SequenceExecutor) TryHold() bool {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.busyLocked() {
		return false
	}
	se.held = true
	return true
}

// ReleaseHold ends TryHold and starts what came in meanwhile.
func (se *SequenceExecutor) ReleaseHold() {
	se.mu.Lock()
	se.held = false
	se.mu.Unlock()
	se.startNextQueued()
}

func (se *SequenceExecutor) findLocked(id string) *Sequence {
	for i := range se.sequences {
		if se.sequences[i].ID == id {
			return &se.sequences[i]
		}
	}
	return nil
}

// beginLocked starts a run. Caller holds se.mu and has checked that nothing
// is running. Suppression is set up in the goroutine: it takes its own lock.
func (se *SequenceExecutor) beginLocked(seq Sequence, mode, chainID string, stopShared bool) {
	seqCopy := se.deepCopySequence(seq)
	ctx, cancel := context.WithCancel(context.Background())
	se.cancelExec = cancel
	phase := ""
	if mode == "restart" {
		phase = "stopping"
	}
	se.execution = se.initExecution(seqCopy, mode, phase)
	se.execution.ChainID = chainID
	se.execution.StopShared = stopShared
	se.execution.Trigger = "manual"
	se.execution.chainPolicy = seqCopy.OnChainFailure
	if chainID != "" && mode == "start" && seqCopy.OnChainFailure == chainFailRetry {
		se.execution.Attempt = 1
		se.execution.MaxAttempts = 1 + seqCopy.ChainRetries
	}
	go func() {
		se.suppressStepsForRun(seqCopy)
		se.runExecution(ctx, seqCopy, mode)
	}()
}

func (se *SequenceExecutor) enqueueLocked(id, mode, chainID string, stopShared bool) error {
	for _, q := range se.queue {
		if q.SequenceID == id && q.Mode == mode && q.TriggerContainer == "" {
			return ErrAlreadyQueued
		}
	}
	if len(se.queue) >= maxQueuedRuns {
		return ErrQueueFull
	}
	se.queueSeq++
	se.queue = append(se.queue, QueuedRun{
		ID:         fmt.Sprintf("q%d", se.queueSeq),
		SequenceID: id,
		Mode:       mode,
		QueuedAt:   time.Now().UTC(),
		ChainID:    chainID,
		StopShared: stopShared,
	})
	return nil
}

func (se *SequenceExecutor) queueCopyLocked() []QueuedRun {
	return append([]QueuedRun{}, se.queue...)
}

// Queue returns the runs waiting to start, in order.
func (se *SequenceExecutor) Queue() []QueuedRun {
	se.mu.RLock()
	defer se.mu.RUnlock()
	return se.queueCopyLocked()
}

// Dequeue removes one queued run. Reports whether it was there.
func (se *SequenceExecutor) Dequeue(qid string) bool {
	se.mu.Lock()
	found := false
	for i, q := range se.queue {
		if q.ID == qid {
			se.queue = append(se.queue[:i:i], se.queue[i+1:]...)
			found = true
			break
		}
	}
	q := se.queueCopyLocked()
	se.mu.Unlock()
	if found {
		se.broadcast(SeqEvent{Type: "seq-queue", Queue: q})
	}
	return found
}

// startNextQueued starts the first queued run whose sequence still exists,
// if nothing is running. Called when a run finishes.
func (se *SequenceExecutor) startNextQueued() {
	se.mu.Lock()
	se.draining = false
	if se.held || len(se.queue) == 0 || (se.execution != nil && se.execution.Status == "running") {
		se.mu.Unlock()
		return
	}
	for len(se.queue) > 0 {
		next := se.queue[0]
		se.queue = se.queue[1:]
		seq := se.findLocked(next.SequenceID)
		if seq == nil {
			continue
		}
		if next.TriggerContainer != "" {
			began, err := se.beginCascadeLocked(*seq, next.TriggerContainer, next.Mode, next.Trigger, true)
			if err != nil {
				log.Printf("SequenceExecutor: queued %s reaction for %q dropped: %v", next.Mode, next.SequenceID, err)
			}
			if began {
				break
			}
			continue
		}
		se.beginLocked(*seq, next.Mode, next.ChainID, next.StopShared)
		break
	}
	q := se.queueCopyLocked()
	se.mu.Unlock()
	se.broadcast(SeqEvent{Type: "seq-queue", Queue: q})
}

// AbortExecution cancels the running execution
// and empties the queue: Cancel means stop everything that was planned.
//
// seqID, when set, must name the running sequence: a Cancel clicked just as
// one run ended must not cancel the queued run that started after it.
func (se *SequenceExecutor) AbortExecution(seqID string) error {
	se.mu.Lock()
	if se.execution == nil || se.execution.Status != "running" || (seqID != "" && se.execution.SequenceID != seqID) {
		se.mu.Unlock()
		return ErrNotRunning
	}
	if se.cancelExec != nil {
		se.cancelExec()
	}
	hadQueue := len(se.queue) > 0
	se.queue = nil
	se.mu.Unlock()
	if hadQueue {
		se.broadcast(SeqEvent{Type: "seq-queue", Queue: []QueuedRun{}})
	}
	return nil
}

func (se *SequenceExecutor) initExecution(seq Sequence, mode, phase string) *SeqExecution {
	steps := stepStates(seq.Stages, false)
	// Preserve RunID across phase transitions of the same logical run
	// (restart mode's stop→start phases, cascade restart's stop→start
	// cascade) so all events emitted during one user-visible run share
	// the same group ID in the events feed. Caller must hold se.mu.Lock.
	now := time.Now().UTC()
	ex := &SeqExecution{
		SequenceID:   seq.ID,
		Mode:         mode,
		Phase:        phase,
		Status:       "running",
		CurrentStep:  0,
		TotalSteps:   len(steps),
		StartedAt:    now,
		Steps:        steps,
		runStartedAt: now,
	}
	if prev := se.execution; prev != nil && prev.SequenceID == seq.ID && prev.Status == "running" {
		// Next phase of the same run: keep what describes the run as a
		// whole, and the stop half's results for the history.
		ex.RunID = prev.RunID
		ex.Trigger = prev.Trigger
		ex.ChainID = prev.ChainID
		ex.StopShared = prev.StopShared
		ex.chainPolicy = prev.chainPolicy
		ex.cascade = prev.cascade
		if !prev.runStartedAt.IsZero() {
			ex.runStartedAt = prev.runStartedAt
		}
		ex.stopSteps = append([]SeqStepState(nil), prev.Steps...)
	}
	if ex.RunID == "" {
		ex.RunID = fmt.Sprintf("seqrun_%d", now.UnixNano())
	}
	return ex
}

// emitSeqEvent publishes a sequence-related event into the shared
// EventBuffer. The current execution's RunID is attached so the events
// feed can group all emissions from one run under a single expandable
// parent. Safe to call when events == nil (tests / headless).
func (se *SequenceExecutor) emitSeqEvent(eventType, action, container, detail string) {
	se.mu.RLock()
	eb := se.events
	runID := ""
	if se.execution != nil {
		runID = se.execution.RunID
	}
	se.mu.RUnlock()
	if eb == nil {
		return
	}
	eb.Add(Event{
		Timestamp:     time.Now(),
		Container:     container,
		Type:          eventType,
		Action:        action,
		Detail:        detail,
		SequenceRunID: runID,
	})
}

// seqDisplayName returns the user-visible name for a sequence ID. Used
// as the Container field on lifecycle events so the events feed shows
// the human-friendly sequence name rather than the slug ID.
func (se *SequenceExecutor) seqDisplayName(seqID string) string {
	se.mu.RLock()
	defer se.mu.RUnlock()
	for i := range se.sequences {
		if se.sequences[i].ID == seqID {
			return se.sequences[i].Name
		}
	}
	return seqID
}

// runExecution is the unified entry point for all execution modes
func (se *SequenceExecutor) runExecution(ctx context.Context, seq Sequence, mode string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("SequenceExecutor: panic in execution: %v", r)
			se.finishExecution("failed", "seq-failed", fmt.Sprintf("internal error: %v", r))
		}
	}()
	se.emitSeqEvent("sequence", "started", seq.Name, mode)

	// Resolve all container name→ID mappings once
	idMap, err := se.resolveAllContainerIDs(ctx)
	if err != nil {
		se.finishExecution("failed", "seq-failed", err.Error())
		return
	}

	switch mode {
	case "start":
		se.runStartWithRetries(ctx, seq, idMap)
	case "stop":
		ok := se.executeStopSteps(ctx, seq, idMap)
		if ok {
			se.finishExecution("complete", "seq-complete", "")
		}
	case "restart":
		// Phase 1: Stop
		ok := se.executeStopSteps(ctx, seq, idMap)
		if !ok {
			return // stop failed or aborted — already finalized
		}

		// Re-resolve IDs for start phase (containers may have changed)
		idMap, err = se.resolveAllContainerIDs(ctx)
		if err != nil {
			se.finishExecution("failed", "seq-failed", err.Error())
			return
		}

		// Phase 2: Reset execution for start phase
		se.mu.Lock()
		se.execution = se.initExecution(seq, "restart", "starting")
		se.mu.Unlock()
		se.broadcastUpdate()

		ok = se.executeStartSteps(ctx, seq, idMap)
		if ok {
			se.finishExecution("complete", "seq-complete", "")
		}
	}
}

// stepStates builds the per-item run state in the order the items will be
// handled: stage order for a start, reverse stage order for a stop. Each
// state records the item's stage index in the sequence, so the UI can match
// states to rows by container name whatever the order.
func stepStates(stages []Stage, reverse bool) []SeqStepState {
	var out []SeqStepState
	for k := range stages {
		si := k
		if reverse {
			si = len(stages) - 1 - k
		}
		for _, it := range stages[si].Items {
			out = append(out, SeqStepState{
				Container: it.Container,
				Stage:     si,
				Required:  it.Critical,
				Status:    "waiting",
			})
		}
	}
	return out
}

// executeStartSteps starts the stages in order. Returns true if every stage
// ran without a Critical failure; false if the run failed or was aborted (the
// execution is already finalized then).
//
// Chain-broken behavior: when a Critical item fails, the run does NOT bail.
// chainBroken flips on, and in every later stage only RunAnyway items run;
// the others are marked skipped. At the end the run is finalized as failed
// with the first failure's message.
func (se *SequenceExecutor) executeStartSteps(ctx context.Context, seq Sequence, idMap map[string]string) bool {
	result, msg := se.startStagesOnce(ctx, seq, idMap)
	switch result {
	case "aborted":
		se.finishExecution("aborted", "seq-aborted", "")
		return false
	case "failed":
		se.finishExecution("failed", "seq-failed", msg)
		return false
	}
	return true
}

// runStartWithRetries runs a start, and when the run is part of a chain
// and the sequence says "retry", tries again after a wait until it works
// or the tries are used up. The wait can be cancelled like any run.
func (se *SequenceExecutor) runStartWithRetries(ctx context.Context, seq Sequence, idMap map[string]string) {
	for try := 0; ; try++ {
		if try > 0 {
			// Auto-restart suppression lasts 10 minutes; renew it so the
			// restart manager stays off these containers on later tries.
			se.suppressStepsForRun(seq)
		}
		result, msg := se.startStagesOnce(ctx, seq, idMap)
		switch result {
		case "ok":
			se.finishExecution("complete", "seq-complete", "")
			return
		case "aborted":
			se.finishExecution("aborted", "seq-aborted", "")
			return
		}
		se.mu.RLock()
		attempt, max := se.execution.Attempt, se.execution.MaxAttempts
		se.mu.RUnlock()
		if max == 0 || attempt >= max {
			se.finishExecution("failed", "seq-failed", msg)
			return
		}
		delay := seq.ChainRetryDelaySeconds
		se.mu.Lock()
		se.execution.Phase = fmt.Sprintf("retry-wait-%d", delay)
		se.execution.PhaseStartedAt = time.Now().UTC()
		se.execution.Error = msg
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "retrying", seq.Name, fmt.Sprintf("try %d of %d in %ds: %s", attempt+1, max, delay, msg))
		select {
		case <-ctx.Done():
			se.mu.Lock()
			se.execution.Error = ""
			se.mu.Unlock()
			se.finishExecution("aborted", "seq-aborted", "")
			return
		case <-time.After(time.Duration(delay) * time.Second):
		}
		fresh, err := se.resolveAllContainerIDs(ctx)
		if err != nil {
			if ctx.Err() != nil {
				se.mu.Lock()
				se.execution.Error = ""
				se.mu.Unlock()
				se.finishExecution("aborted", "seq-aborted", "")
				return
			}
			se.finishExecution("failed", "seq-failed", err.Error())
			return
		}
		idMap = fresh
		se.mu.Lock()
		se.execution.Steps = stepStates(seq.Stages, false)
		se.execution.TotalSteps = len(se.execution.Steps)
		se.execution.CurrentStep = 0
		se.execution.Attempt = attempt + 1
		se.execution.Phase = ""
		se.execution.Error = ""
		se.mu.Unlock()
	}
}

// startStagesOnce starts the stages once. Returns "ok", "failed" (with the
// first error) or "aborted"; finishing the run is up to the caller.
func (se *SequenceExecutor) startStagesOnce(ctx context.Context, seq Sequence, idMap map[string]string) (string, string) {
	se.broadcastUpdate()

	offset := 0
	chainBroken := false
	var firstErr error
	for _, stage := range seq.Stages {
		if err := ctx.Err(); err != nil {
			se.mu.Lock()
			se.skipRemaining(offset)
			se.mu.Unlock()
			return "aborted", ""
		}

		// runIdx holds the positions (in stage.Items, and so in the
		// execution's step list from offset) of the items that run.
		runIdx := make([]int, 0, len(stage.Items))
		var skippedNames []string
		se.mu.Lock()
		for j, it := range stage.Items {
			if !chainBroken || it.RunAnyway {
				runIdx = append(runIdx, j)
				continue
			}
			if se.execution != nil && offset+j < len(se.execution.Steps) && se.execution.Steps[offset+j].Status == "waiting" {
				se.execution.Steps[offset+j].Status = "skipped"
				se.execution.Steps[offset+j].Log = "Skipped, an earlier critical step failed"
				skippedNames = append(skippedNames, it.Container)
			}
		}
		se.mu.Unlock()
		// emitSeqEvent takes RLock, so emit outside the lock.
		for _, name := range skippedNames {
			se.emitSeqEvent("sequence", "skipped", name, "upstream critical step failed")
		}

		if len(runIdx) > 0 {
			if err := se.executeGroupStart(ctx, stage.Items, runIdx, offset, idMap); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				chainBroken = true
			}
		}
		offset += len(stage.Items)
	}
	// An abort during the last stage ends the loop without passing the
	// check at the top, so check once more.
	if ctx.Err() != nil {
		return "aborted", ""
	}
	if chainBroken {
		msg := ""
		if firstErr != nil {
			msg = firstErr.Error()
		}
		return "failed", msg
	}
	return "ok", ""
}

// executeStopSteps stops the stages in reverse order: the last stage first,
// each stage in parallel, and a stage only after every later stage is done.
// Returns true if all completed.
func (se *SequenceExecutor) executeStopSteps(ctx context.Context, seq Sequence, idMap map[string]string) bool {
	reversed := reverseStages(seq.Stages)

	// Re-order the step states to match the stop order.
	se.mu.Lock()
	stopShared := false
	if se.execution != nil {
		se.execution.Steps = stepStates(seq.Stages, true)
		se.execution.TotalSteps = len(se.execution.Steps)
		se.execution.CurrentStep = 0
		stopShared = se.execution.StopShared
	}
	se.mu.Unlock()
	se.broadcastUpdate()

	var kept map[string]string
	if !stopShared {
		kept = se.sharedInUse(ctx, seq)
	}

	offset := 0
	for _, stage := range reversed {
		if err := ctx.Err(); err != nil {
			se.mu.Lock()
			se.skipRemaining(offset)
			se.mu.Unlock()
			se.finishExecution("aborted", "seq-aborted", "")
			return false
		}

		if err := se.executeGroupStop(ctx, stage.Items, offset, idMap, kept); err != nil {
			se.mu.Lock()
			se.skipRemaining(offset + len(stage.Items))
			se.mu.Unlock()
			se.finishExecution("failed", "seq-failed", err.Error())
			return false
		}
		offset += len(stage.Items)
	}
	if ctx.Err() != nil {
		se.finishExecution("aborted", "seq-aborted", "")
		return false
	}
	return true
}

// executeGroupStart starts the items at runIdx of one stage in parallel and
// waits for all of them. Each item's state lives at offset+index. Returns an
// error if a Critical item failed.
func (se *SequenceExecutor) executeGroupStart(ctx context.Context, items []StageItem, runIdx []int, offset int, idMap map[string]string) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var groupErr error

	for _, j := range runIdx {
		wg.Add(1)
		go func(it StageItem, idx int) {
			defer wg.Done()
			err := se.startSingleContainer(ctx, it, idx, idMap)
			if err != nil && it.Critical {
				mu.Lock()
				if groupErr == nil {
					groupErr = fmt.Errorf("critical step %s failed: %v", it.Container, err)
				}
				mu.Unlock()
			}
		}(items[j], offset+j)
	}

	wg.Wait()

	// Update CurrentStep to end of the stage (avoids nondeterministic
	// parallel writes).
	se.mu.Lock()
	se.execution.CurrentStep = offset + len(items)
	se.mu.Unlock()

	return groupErr
}

// executeGroupStop stops all items of one stage in parallel. Returns an
// error if a Critical item failed to stop.
func (se *SequenceExecutor) executeGroupStop(ctx context.Context, items []StageItem, offset int, idMap map[string]string, kept map[string]string) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var groupErr error

	for j, it := range items {
		wg.Add(1)
		go func(it StageItem, idx int) {
			defer wg.Done()
			if user, ok := kept[it.Container]; ok {
				se.keepStep(it, idx, user)
				return
			}
			err := se.stopSingleContainer(ctx, it, idx, idMap)
			if err != nil && it.Critical {
				mu.Lock()
				if groupErr == nil {
					groupErr = fmt.Errorf("critical step %s failed: %v", it.Container, err)
				}
				mu.Unlock()
			}
		}(it, offset+j)
	}

	wg.Wait()

	se.mu.Lock()
	se.execution.CurrentStep = offset + len(items)
	se.mu.Unlock()

	return groupErr
}

// startSingleContainer starts one container, optionally waits for healthy
func (se *SequenceExecutor) startSingleContainer(ctx context.Context, step StageItem, idx int, idMap map[string]string) error {
	start := time.Now()

	// Mark as starting
	se.mu.Lock()
	se.execution.Steps[idx].Status = "starting"
	se.execution.Steps[idx].Log = "Starting container..."
	se.mu.Unlock()
	se.broadcastUpdate()
	se.emitSeqEvent("sequence", "starting", step.Container, "")

	// Look up container ID from pre-resolved map
	containerID, ok := idMap[step.Container]
	if !ok {
		if step.Critical {
			se.mu.Lock()
			se.execution.Steps[idx].Status = "failed"
			se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
			se.execution.Steps[idx].Log = fmt.Sprintf("Container not found: %s", step.Container)
			se.mu.Unlock()
			se.broadcastUpdate()
			se.emitSeqEvent("sequence", "failed", step.Container, "container not found")
			return fmt.Errorf("container not found: %s", step.Container)
		}
		// Non-required: skip directly (no failed flash)
		se.mu.Lock()
		se.execution.Steps[idx].Status = "skipped"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = "Skipped — container not found"
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "skipped", step.Container, "container not found")
		return nil
	}

	// Check if already running
	inspectCtx, inspectCancel := context.WithTimeout(ctx, 5*time.Second)
	inspect, err := se.docker.ContainerInspect(inspectCtx, containerID)
	inspectCancel()
	if err == nil && inspect.State.Running {
		// An item that must be healthy still has to be healthy: on a retry
		// the container that failed its health check is left running, and
		// "already running" alone would wave it through.
		h := inspect.State.Health
		if step.Ready == readyHealthy && h != nil && h.Status != "healthy" {
			se.mu.Lock()
			se.execution.Steps[idx].Log = "Already running, waiting for healthy..."
			se.mu.Unlock()
			se.broadcastUpdate()
			if err := se.waitForHealthy(ctx, containerID, waitHealthyUnhealthyGrace, waitHealthyMaxWait); err != nil {
				se.mu.Lock()
				se.execution.Steps[idx].Status = "failed"
				se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
				se.execution.Steps[idx].Log = fmt.Sprintf("Health check failed: %v", err)
				se.mu.Unlock()
				se.broadcastUpdate()
				se.emitSeqEvent("sequence", "failed", step.Container, "health check failed: "+err.Error())
				return err
			}
		}
		se.mu.Lock()
		se.execution.Steps[idx].Status = "done"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = "Already running"
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "done", step.Container, "already running")
		return nil
	}

	// Start container
	startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
	err = se.docker.ContainerStart(startCtx, containerID, container.StartOptions{})
	startCancel()
	if err != nil {
		se.mu.Lock()
		se.execution.Steps[idx].Status = "failed"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = fmt.Sprintf("Failed to start: %v", err)
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "failed", step.Container, err.Error())
		return err
	}

	// Ready "healthy": wait for the healthcheck to pass.
	if step.Ready == readyHealthy {
		se.mu.Lock()
		se.execution.Steps[idx].Log = "Started — waiting for healthy..."
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "waiting-healthy", step.Container, "")

		if err := se.waitForHealthy(ctx, containerID, waitHealthyUnhealthyGrace, waitHealthyMaxWait); err != nil {
			se.mu.Lock()
			se.execution.Steps[idx].Status = "failed"
			se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
			se.execution.Steps[idx].Log = fmt.Sprintf("Health check failed: %v", err)
			se.mu.Unlock()
			se.broadcastUpdate()
			se.emitSeqEvent("sequence", "failed", step.Container, "health check failed: "+err.Error())
			return err
		}
	}

	se.mu.Lock()
	se.execution.Steps[idx].Status = "done"
	se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
	if step.Ready == readyHealthy {
		se.execution.Steps[idx].Log = "Started — health check passed"
	} else {
		se.execution.Steps[idx].Log = "Started"
	}
	se.mu.Unlock()
	se.broadcastUpdate()
	if step.ExtraWaitSeconds == 0 {
		// Only emit "done" once per step; if a delay follows we emit it
		// after the delay completes (below).
		se.emitSeqEvent("sequence", "done", step.Container, fmt.Sprintf("%.1fs", time.Since(start).Seconds()))
	} else {
		se.emitSeqEvent("sequence", "started", step.Container, fmt.Sprintf("%.1fs", time.Since(start).Seconds()))
	}

	// Apply post-start delay if configured
	if step.ExtraWaitSeconds > 0 {
		se.mu.Lock()
		se.execution.Steps[idx].Status = "delaying"
		se.execution.Steps[idx].Log = fmt.Sprintf("Waiting %ds after start...", step.ExtraWaitSeconds)
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "delaying", step.Container, fmt.Sprintf("%ds", step.ExtraWaitSeconds))

		select {
		case <-ctx.Done():
			se.mu.Lock()
			se.execution.Steps[idx].Status = "done"
			se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
			se.execution.Steps[idx].Log = "Delay interrupted"
			se.mu.Unlock()
			se.broadcastUpdate()
			se.emitSeqEvent("sequence", "done", step.Container, "delay interrupted")
			return nil // container started OK; let outer loop detect abort via ctx
		case <-time.After(time.Duration(step.ExtraWaitSeconds) * time.Second):
		}

		se.mu.Lock()
		se.execution.Steps[idx].Status = "done"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = fmt.Sprintf("Started — %ds delay complete", step.ExtraWaitSeconds)
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "done", step.Container, fmt.Sprintf("%.1fs (incl. %ds delay)", time.Since(start).Seconds(), step.ExtraWaitSeconds))
	}

	return nil
}

// keepStep marks an item that a stop leaves running because another
// sequence still uses it.
func (se *SequenceExecutor) keepStep(it StageItem, idx int, user string) {
	se.mu.Lock()
	se.execution.Steps[idx].Status = "kept"
	se.execution.Steps[idx].Log = "Kept running, used by " + user
	se.mu.Unlock()
	se.broadcastUpdate()
	se.emitSeqEvent("sequence", "kept", it.Container, "used by "+user)
}

// sharedInUse returns the items of seq that a stop should leave running,
// each with the name of the sequence that still uses it. An item is kept
// when another sequence contains it and has at least one other container
// running that this run does not stop. On a Docker error it returns nil:
// stopping as asked is the safer failure than keeping things running.
func (se *SequenceExecutor) sharedInUse(ctx context.Context, seq Sequence) map[string]string {
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ctrs, err := se.docker.ContainerList(listCtx, container.ListOptions{All: true})
	if err != nil {
		log.Printf("SequenceExecutor: shared check skipped: %v", err)
		return nil
	}
	running := make(map[string]bool)
	for _, c := range ctrs {
		if c.State != "running" {
			continue
		}
		for _, n := range c.Names {
			running[strings.TrimPrefix(n, "/")] = true
		}
	}
	inRun := make(map[string]bool)
	for _, it := range flattenStages(seq.Stages) {
		inRun[it.Container] = true
	}

	se.mu.RLock()
	defer se.mu.RUnlock()
	kept := make(map[string]string)
	for i := range se.sequences {
		other := &se.sequences[i]
		if other.ID == seq.ID {
			continue
		}
		items := flattenStages(other.Stages)
		active := false
		for _, it := range items {
			if !inRun[it.Container] && running[it.Container] {
				active = true
				break
			}
		}
		if !active {
			continue
		}
		for _, it := range items {
			if inRun[it.Container] {
				if _, done := kept[it.Container]; !done {
					kept[it.Container] = other.Name
				}
			}
		}
	}
	return kept
}

// stopSingleContainer stops one container with its own stop timeout.
func (se *SequenceExecutor) stopSingleContainer(ctx context.Context, step StageItem, idx int, idMap map[string]string) error {
	start := time.Now()

	se.mu.Lock()
	se.execution.Steps[idx].Status = "stopping"
	se.execution.Steps[idx].Log = "Stopping container..."
	se.mu.Unlock()
	se.broadcastUpdate()
	se.emitSeqEvent("sequence", "stopping", step.Container, "")

	containerID, ok := idMap[step.Container]
	if !ok {
		if step.Critical {
			se.mu.Lock()
			se.execution.Steps[idx].Status = "failed"
			se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
			se.execution.Steps[idx].Log = fmt.Sprintf("Container not found: %s", step.Container)
			se.mu.Unlock()
			se.broadcastUpdate()
			se.emitSeqEvent("sequence", "failed", step.Container, "container not found")
			return fmt.Errorf("container not found: %s", step.Container)
		}
		se.mu.Lock()
		se.execution.Steps[idx].Status = "skipped"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = "Skipped — container not found"
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "skipped", step.Container, "container not found")
		return nil
	}

	// Check if already stopped
	inspectCtx, inspectCancel := context.WithTimeout(ctx, 5*time.Second)
	inspect, err := se.docker.ContainerInspect(inspectCtx, containerID)
	inspectCancel()
	if err == nil && !inspect.State.Running {
		se.mu.Lock()
		se.execution.Steps[idx].Status = "done"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = "Already stopped"
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "stopped", step.Container, "already stopped")
		return nil
	}

	timeout := step.stopTimeout()
	stopOpts := container.StopOptions{Timeout: &timeout}
	stopCtx, stopCancel := context.WithTimeout(ctx, time.Duration(timeout+5)*time.Second)
	err = se.docker.ContainerStop(stopCtx, containerID, stopOpts)
	stopCancel()
	if err != nil {
		se.mu.Lock()
		se.execution.Steps[idx].Status = "failed"
		se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
		se.execution.Steps[idx].Log = fmt.Sprintf("Failed to stop: %v", err)
		se.mu.Unlock()
		se.broadcastUpdate()
		se.emitSeqEvent("sequence", "failed", step.Container, err.Error())
		return err
	}

	se.mu.Lock()
	se.execution.Steps[idx].Status = "done"
	se.execution.Steps[idx].Elapsed = time.Since(start).Seconds()
	se.execution.Steps[idx].Log = "Stopped"
	se.mu.Unlock()
	se.broadcastUpdate()
	se.emitSeqEvent("sequence", "stopped", step.Container, fmt.Sprintf("%.1fs", time.Since(start).Seconds()))
	return nil
}

// resolveAllContainerIDs builds a name→ID map with a single Docker API call
func (se *SequenceExecutor) resolveAllContainerIDs(ctx context.Context) (map[string]string, error) {
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	containers, err := se.docker.ContainerList(listCtx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	result := make(map[string]string, len(containers))
	for _, c := range containers {
		for _, n := range c.Names {
			result[strings.TrimPrefix(n, "/")] = c.ID
		}
	}
	return result, nil
}

// waitForHealthy polls container health and respects Docker's own state machine
// rather than imposing a wallclock budget on the whole wait.
//
//   - "starting"  → keep waiting indefinitely. Docker bounds this itself via the
//     healthcheck's start_period + retries × interval, after which it flips to
//     unhealthy. A hard wallclock here would abort containers that are simply
//     slow to warm up (e.g. SWAG takes ~30–50 s to issue certs and reload nginx).
//   - "healthy"   → done.
//   - "unhealthy" → start a grace window. If state flips back to starting/healthy
//     within unhealthyGrace, reset and keep waiting. This is what lets constat's
//     own auto-restart-on-unhealthy manager (or any external recovery) recycle a
//     transiently-bad container without the sequence aborting underneath it. If
//     the container is still unhealthy when the grace expires, fail the step.
//   - No healthcheck defined → running counts as healthy.
//
// maxWait is a defence-in-depth absolute cap to keep a misconfigured healthcheck
// (or a pathological restart loop) from hanging the sequence forever. Pass 0 to
// disable. Callers still get ctx-based abort and container-stopped detection.
func (se *SequenceExecutor) waitForHealthy(ctx context.Context, containerID string, unhealthyGrace, maxWait time.Duration) error {
	var deadlineCh <-chan time.Time
	if maxWait > 0 {
		deadlineCh = time.After(maxWait)
	}
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var unhealthySince time.Time

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("aborted")
		case <-deadlineCh:
			return fmt.Errorf("timeout after %s waiting for healthy", maxWait)
		case <-ticker.C:
			inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			inspect, err := se.docker.ContainerInspect(inspectCtx, containerID)
			cancel()
			if err != nil {
				continue
			}
			if !inspect.State.Running {
				return fmt.Errorf("container stopped unexpectedly")
			}
			if inspect.State.Health == nil {
				return nil
			}
			switch inspect.State.Health.Status {
			case "healthy":
				return nil
			case "unhealthy":
				if unhealthyGrace == 0 {
					return errors.New(formatUnhealthyMsg(inspect.State.Health.Log))
				}
				if unhealthySince.IsZero() {
					unhealthySince = time.Now()
					continue
				}
				if time.Since(unhealthySince) >= unhealthyGrace {
					return errors.New(formatUnhealthyMsg(inspect.State.Health.Log))
				}
			default:
				// "starting" (or anything else Docker may introduce) — keep
				// waiting and reset any unhealthy grace timer so a successful
				// recovery clears the slate.
				unhealthySince = time.Time{}
			}
		}
	}
}

// formatUnhealthyMsg builds a user-facing "unhealthy" error string, appending
// the last healthcheck log line when one is available.
func formatUnhealthyMsg(hlog []*container.HealthcheckResult) string {
	if len(hlog) == 0 {
		return "unhealthy"
	}
	last := hlog[len(hlog)-1]
	if last == nil {
		return "unhealthy"
	}
	return fmt.Sprintf("unhealthy: %s", strings.TrimSpace(last.Output))
}
