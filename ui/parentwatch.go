package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
)

// Parent watch: containers that use another container's network (for
// example qBittorrent behind a VPN container) lose that network when the
// other container is restarted or replaced by something else than Constat:
// Unraid, CA Auto Update, docker compose, a plain docker restart. Docker
// does not reconnect them. The parent watch notices the parent starting,
// waits until it is ready and gives each dependent its network back:
//
//   - parent restarted (same ID): restart the dependent
//   - parent replaced (new ID): recreate the dependent on the new parent
//   - dependent could not start while the parent was down: start it
//
// Docker stores the parent's ID, not its name. Once the parent is replaced,
// the old ID says nothing about whose it was, so Constat remembers which
// name each parent ID belonged to while both exist.
//
// The watch is off by default, and parents that ContainerNetwork AutoFix
// looks after are left to it.

const parentWatchPath = "/config/parent-watch.json"

const (
	pwOK       = "ok"       // in the parent's current network, or stopped as it should be
	pwLost     = "lost"     // needs its network back
	pwWaiting  = "waiting"  // the parent is not running, nothing to do yet
	pwStopped  = "stopped"  // stopped, left stopped
	pwOrphaned = "orphaned" // its parent is gone, or unknown

	actRestart  = "restart"
	actRecreate = "recreate"
	actStart    = "start"

	pwRunsKept = 50
)

// DependentStatus is one container that uses a parent's network.
type DependentStatus struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Status string `json:"status"`
	// Action is what a repair does to it, or "".
	Action string `json:"action,omitempty"`
	Reason string `json:"reason,omitempty"`

	id     string
	target string // the parent ID it points at
}

// ParentStatus is one container whose network others use.
type ParentStatus struct {
	Name    string `json:"name"`
	ID      string `json:"id,omitempty"`
	Running bool   `json:"running"`
	Health  string `json:"health,omitempty"`
	// Watched: the watch is on, this parent is ticked and CNAF does not
	// look after it.
	Watched    bool              `json:"watched"`
	Skipped    bool              `json:"skipped,omitempty"`
	CNAF       bool              `json:"cnaf,omitempty"`
	Dependents []DependentStatus `json:"dependents"`
	LastRun    *ParentRun        `json:"lastRun,omitempty"`
	Busy       bool              `json:"busy,omitempty"`
	// Fixable counts the dependents Repair now would act on.
	Fixable int `json:"fixable"`

	startedAt string
}

// ParentRun is one repair pass.
type ParentRun struct {
	Parent   string    `json:"parent"`
	Trigger  string    `json:"trigger"` // start, startup, manual
	At       time.Time `json:"at"`
	Finished time.Time `json:"finished,omitempty"`
	// State is running, ok (repaired), nothing (nothing to do) or problem.
	State   string           `json:"state"`
	Steps   []ParentStep     `json:"steps"`
	Results []RecreateResult `json:"results"`
	Error   string           `json:"error,omitempty"`
}

// ParentStep is one step of a pass, for the Activity view.
type ParentStep struct {
	At     time.Time `json:"at"`
	State  string    `json:"state"`            // busy, ok, warn, error, skip
	Target string    `json:"target,omitempty"` // the container, for steps on one
	Text   string    `json:"text"`
	Note   string    `json:"note,omitempty"`
}

// ParentLogLine is one line of the parent watch log.
type ParentLogLine struct {
	At    time.Time `json:"at"`
	Level string    `json:"level"` // info, ok, warn, error
	Text  string    `json:"text"`
}

const pwLogKept = 1000

type parentWatchSettings struct {
	enabled       bool
	skip          map[string]bool
	healthTimeout time.Duration
	fixedWait     time.Duration
	startStopped  bool
	fixOnStart    bool
}

func parentSettingsFrom(cfg *ConfigData) parentWatchSettings {
	s := parentWatchSettings{healthTimeout: 300 * time.Second, fixedWait: 15 * time.Second, fixOnStart: true, skip: map[string]bool{}}
	if cfg == nil {
		return s
	}
	s.enabled = cfg.ParentWatchEnabled == "true"
	s.startStopped = cfg.ParentWatchStartStopped == "true"
	s.fixOnStart = cfg.ParentWatchFixOnStart != "false"
	if n, err := strconv.Atoi(strings.TrimSpace(cfg.ParentWatchHealthTimeout)); err == nil && n >= 10 && n <= 3600 {
		s.healthTimeout = time.Duration(n) * time.Second
	}
	if n, err := strconv.Atoi(strings.TrimSpace(cfg.ParentWatchWait)); err == nil && n >= 0 && n <= 600 {
		s.fixedWait = time.Duration(n) * time.Second
	}
	for _, n := range strings.Split(cfg.ParentWatchSkip, ",") {
		if n = strings.TrimSpace(n); n != "" {
			s.skip[n] = true
		}
	}
	return s
}

// ---- assessing ----

// assessParents works out, from every container on the host, which ones use
// another one's network and what each of them needs. known maps parent IDs
// to the names they had; it is updated with what is seen now.
func assessParents(list []container.InspectResponse, known map[string]string, startStopped bool) []ParentStatus {
	byID := map[string]*container.InspectResponse{}
	byName := map[string]*container.InspectResponse{}
	for i := range list {
		c := &list[i]
		if c.ContainerJSONBase == nil || c.State == nil || c.HostConfig == nil {
			continue
		}
		name := strings.TrimPrefix(c.Name, "/")
		if isSwapName(name) || strings.HasSuffix(name, "-cnaf-old") {
			continue
		}
		byID[c.ID] = c
		byName[name] = c
	}
	find := func(ref string) *container.InspectResponse {
		if c := byID[ref]; c != nil {
			return c
		}
		if c := byName[ref]; c != nil {
			return c
		}
		if len(ref) >= 12 {
			for id, c := range byID {
				if strings.HasPrefix(id, ref) {
					return c
				}
			}
		}
		return nil
	}

	parents := map[string]*ParentStatus{}
	parentOf := func(name string, c *container.InspectResponse) *ParentStatus {
		p := parents[name]
		if p == nil {
			p = &ParentStatus{Name: name, Dependents: []DependentStatus{}}
			if c != nil {
				p.ID, p.Running, p.startedAt = c.ID, c.State.Running, c.State.StartedAt
				if c.State.Health != nil {
					p.Health = c.State.Health.Status
				}
			}
			parents[name] = p
		}
		return p
	}
	var orphans []DependentStatus
	referenced := map[string]bool{}

	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		c := byName[name]
		target, ok := strings.CutPrefix(string(c.HostConfig.NetworkMode), "container:")
		if !ok || target == "" {
			continue
		}
		referenced[target] = true
		d := DependentStatus{Name: name, State: c.State.Status, id: c.ID, target: target}
		running := c.State.Running
		blocked := startWasBlocked(c.State)

		if pc := find(target); pc != nil {
			pname := strings.TrimPrefix(pc.Name, "/")
			known[pc.ID] = pname
			p := parentOf(pname, pc)
			switch {
			case !pc.State.Running:
				d.Status = pwWaiting
				if running {
					d.Reason = pname + " is not running"
				}
			case running && startedBefore(c.State, pc.State):
				d.Status, d.Action, d.Reason = pwLost, actRestart, pname+" was restarted after it"
			case running:
				d.Status = pwOK
			case blocked:
				d.Status, d.Action, d.Reason = pwLost, actStart, "could not start while "+pname+" was not running"
			case startStopped:
				d.Status, d.Action = pwStopped, actStart
			default:
				d.Status = pwStopped
			}
			p.Dependents = append(p.Dependents, d)
			continue
		}

		pname := known[target]
		pc := byName[pname]
		if pname == "" || pc == nil {
			d.Status = pwOrphaned
			if pname != "" {
				d.Reason = pname + ", whose network it used, no longer exists"
			} else {
				d.Reason = "the container whose network it used is gone, and Constat does not know which one it was"
			}
			if pname != "" {
				p := parentOf(pname, nil)
				p.Dependents = append(p.Dependents, d)
			} else {
				orphans = append(orphans, d)
			}
			continue
		}
		p := parentOf(pname, pc)
		if !pc.State.Running {
			d.Status, d.Reason = pwWaiting, pname+" was replaced and is not running"
		} else {
			d.Status, d.Action, d.Reason = pwLost, actRecreate, pname+" was replaced"
		}
		p.Dependents = append(p.Dependents, d)
	}

	// Forget IDs that neither exist nor are pointed at any more.
	for id := range known {
		if byID[id] == nil && !referenced[id] {
			delete(known, id)
		}
	}

	out := make([]ParentStatus, 0, len(parents)+1)
	for _, p := range parents {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	if len(orphans) > 0 {
		out = append(out, ParentStatus{Name: "", Dependents: orphans})
	}
	return out
}

// startWasBlocked reports whether the last attempt to start a container
// failed because the container whose network it uses was not running.
// Something tried to start it, so it is meant to run.
func startWasBlocked(s *container.State) bool {
	if s == nil || (s.Status != "created" && s.Status != "exited") {
		return false
	}
	return strings.Contains(s.Error, "cannot join network") && strings.Contains(s.Error, "non running container")
}

// ---- the watch ----

type parentMemory struct {
	// Known maps parent container IDs to their names.
	Known map[string]string `json:"known"`
	Runs  []ParentRun       `json:"runs"`
	Log   []ParentLogLine   `json:"log"`
}

type ParentWatch struct {
	app *App
	u   *ContainerUpdater

	settings func() parentWatchSettings
	sleep    func(ctx context.Context, d time.Duration) bool
	path     string

	mu      sync.Mutex
	mem     parentMemory
	starts  map[string]int  // start events per parent
	active  map[string]bool // a pass is running or waiting
	parents map[string]bool // names seen as parents at the last look
	refresh *time.Timer
	current map[string]*ParentRun // passes running now
}

func NewParentWatch(app *App, u *ContainerUpdater) *ParentWatch {
	w := &ParentWatch{
		app: app, u: u, path: parentWatchPath,
		starts: map[string]int{}, active: map[string]bool{}, parents: map[string]bool{}, current: map[string]*ParentRun{},
	}
	w.settings = func() parentWatchSettings {
		cfg, err := ReadConfig(configPath)
		if err != nil {
			return parentSettingsFrom(nil)
		}
		return parentSettingsFrom(cfg)
	}
	w.sleep = func(ctx context.Context, d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	w.mem = w.load()
	return w
}

func (w *ParentWatch) load() parentMemory {
	var m parentMemory
	raw, err := os.ReadFile(w.path) // #nosec G304 -- fixed path
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Parent watch: cannot read %s: %v", w.path, err)
	}
	if m.Known == nil {
		m.Known = map[string]string{}
	}
	return m
}

// save writes the memory. Call with w.mu held.
func (w *ParentWatch) save() {
	raw, err := json.MarshalIndent(w.mem, "", "  ")
	if err == nil {
		err = atomicWriteFile(w.path, raw, 0664)
	}
	if err != nil {
		log.Printf("Parent watch: cannot save %s: %v", w.path, err)
	}
}

// Status looks at every container now and returns the parents with their
// dependents. It also refreshes which name each parent ID has.
func (w *ParentWatch) Status(ctx context.Context) ([]ParentStatus, error) {
	list, err := w.inspectAll(ctx)
	if err != nil {
		return nil, err
	}
	s := w.settings()
	w.mu.Lock()
	before := len(w.mem.Known)
	changed := false
	known := make(map[string]string, len(w.mem.Known))
	for k, v := range w.mem.Known {
		known[k] = v
	}
	out := assessParents(list, known, s.startStopped)
	if len(known) != before {
		changed = true
	} else {
		for k, v := range known {
			if w.mem.Known[k] != v {
				changed = true
				break
			}
		}
	}
	w.mem.Known = known
	if changed {
		w.save()
	}
	w.parents = map[string]bool{}
	for i := range out {
		p := &out[i]
		if p.Name == "" {
			continue
		}
		w.parents[p.Name] = true
		p.Busy = w.active[p.Name]
		p.Fixable = fixable(*p, s.startStopped)
		for j := len(w.mem.Runs) - 1; j >= 0; j-- {
			if w.mem.Runs[j].Parent == p.Name {
				r := w.mem.Runs[j]
				p.LastRun = &r
				break
			}
		}
	}
	w.mu.Unlock()

	cnaf := w.cnafMasters(ctx)
	for i := range out {
		p := &out[i]
		if p.Name == "" {
			continue
		}
		p.Skipped = s.skip[p.Name]
		p.CNAF = cnaf[p.Name]
		p.Watched = s.enabled && !p.Skipped && !p.CNAF
	}
	return out, nil
}

func (w *ParentWatch) inspectAll(ctx context.Context) ([]container.InspectResponse, error) {
	raw, err := w.u.docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	out := make([]container.InspectResponse, 0, len(raw))
	for _, c := range raw {
		info, err := w.u.docker.ContainerInspect(ctx, c.ID)
		if err != nil {
			continue // removed since the list was made
		}
		out = append(out, info)
	}
	return out, nil
}

// cnafMasters returns the parents a running ContainerNetwork AutoFix looks
// after.
func (w *ParentWatch) cnafMasters(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	list, err := w.u.docker.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return out
	}
	for _, c := range list {
		if !isCNAFImage(c.Image) {
			continue
		}
		info, err := w.u.docker.ContainerInspect(ctx, c.ID)
		if err != nil || info.Config == nil {
			continue
		}
		for _, m := range cnafMasters(info.Config.Env) {
			out[m] = true
		}
	}
	return out
}

// Runs returns the passes running now and the last ones, newest first.
func (w *ParentWatch) Runs(parent string) []ParentRun {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []ParentRun
	for _, r := range w.current {
		if parent == "" || r.Parent == parent {
			c := *r
			c.Steps = append([]ParentStep(nil), r.Steps...)
			c.Results = append([]RecreateResult(nil), r.Results...)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	for i := len(w.mem.Runs) - 1; i >= 0; i-- {
		if parent == "" || w.mem.Runs[i].Parent == parent {
			out = append(out, w.mem.Runs[i])
		}
	}
	return out
}

// Log returns the parent watch log, oldest first.
func (w *ParentWatch) Log() []ParentLogLine {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]ParentLogLine(nil), w.mem.Log...)
}

// logf writes a line to Constat's log and to the parent watch log.
func (w *ParentWatch) logf(level, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	log.Printf("Parent watch: %s", text)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.mem.Log = append(w.mem.Log, ParentLogLine{At: time.Now().UTC(), Level: level, Text: text})
	if len(w.mem.Log) > pwLogKept {
		w.mem.Log = w.mem.Log[len(w.mem.Log)-pwLogKept:]
	}
	w.save()
}

// step adds a step to a running pass and returns its index.
func (w *ParentWatch) step(run *ParentRun, st ParentStep) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	st.At = time.Now().UTC()
	run.Steps = append(run.Steps, st)
	return len(run.Steps) - 1
}

// setStep replaces a step, for example a wait that has ended.
func (w *ParentWatch) setStep(run *ParentRun, i int, st ParentStep) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st.At = run.Steps[i].At
	run.Steps[i] = st
}

// OnEvent is called for every Docker container event.
func (w *ParentWatch) OnEvent(name, action string) {
	if w == nil || isSwapName(name) {
		return
	}
	switch action {
	case "start":
		w.mu.Lock()
		parent := w.parents[name]
		w.mu.Unlock()
		if parent {
			w.onParentStart(name)
		}
		w.later()
	case "create", "destroy", "rename":
		w.later()
	}
}

// later refreshes the picture a little after a burst of events.
func (w *ParentWatch) later() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.refresh != nil {
		w.refresh.Stop()
	}
	w.refresh = time.AfterFunc(3*time.Second, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := w.Status(ctx); err != nil {
			log.Printf("Parent watch: %v", err)
		}
	})
}

// Run keeps the remembered parent names fresh and repairs what broke while
// Constat was not running. Call after the update recovery.
func (w *ParentWatch) Run(ctx context.Context) {
	w.startup(ctx)
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sctx, cancel := context.WithTimeout(ctx, time.Minute)
			if _, err := w.Status(sctx); err != nil {
				log.Printf("Parent watch: %v", err)
			}
			cancel()
		}
	}
}

func (w *ParentWatch) startup(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	parents, err := w.Status(sctx)
	cancel()
	if err != nil {
		log.Printf("Parent watch: %v", err)
		return
	}
	s := w.settings()
	if !s.enabled {
		return
	}
	for _, p := range parents {
		if p.Name == "" || !p.Watched || !p.Running || !needsRepair(p) {
			continue
		}
		var lost []string
		for _, d := range p.Dependents {
			if d.Action != "" {
				lost = append(lost, d.Name)
			}
		}
		if !s.fixOnStart {
			w.logf("warn", "%s: %s lost the network while Constat was not running. Repair when Constat starts is off, so they are left as they are", p.Name, strings.Join(lost, ", "))
			continue
		}
		w.logf("warn", "%s: %s lost the network while Constat was not running, repairing", p.Name, strings.Join(lost, ", "))
		w.begin(p.Name, "startup")
	}
}

// fixable counts the dependents a pass would act on. A dependent that was
// stopped before is left alone unless stopped ones are started.
func fixable(p ParentStatus, startStopped bool) int {
	n := 0
	for _, d := range p.Dependents {
		if d.Action == "" || (d.Action == actStart && d.Status == pwStopped && !startStopped) {
			continue
		}
		n++
	}
	return n
}

func needsRepair(p ParentStatus) bool {
	for _, d := range p.Dependents {
		if d.Action != "" {
			return true
		}
	}
	return false
}

// Repair starts a pass for a parent at once, without waiting for it to
// settle. Returns an error when there is nothing it can do.
func (w *ParentWatch) Repair(ctx context.Context, parent string) error {
	info, err := w.u.docker.ContainerInspect(ctx, parent)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", parent, err)
	}
	if info.State == nil || !info.State.Running {
		return fmt.Errorf("%s is not running", parent)
	}
	if w.cnafMasters(ctx)[parent] {
		return fmt.Errorf("ContainerNetwork AutoFix looks after %s", parent)
	}
	if !w.begin(parent, "manual") {
		return fmt.Errorf("%s is being repaired already", parent)
	}
	return nil
}

func (w *ParentWatch) onParentStart(name string) {
	// Constat's own update of this container moves the dependents along.
	if !w.u.repairing() && (w.u.Works(name) || w.u.quiet.muted(name)) {
		return
	}
	s := w.settings()
	if !s.enabled || s.skip[name] {
		return
	}
	w.mu.Lock()
	w.starts[name]++
	w.mu.Unlock()
	w.begin(name, "start")
}

// begin starts a pass for a parent unless one is already on its way. A
// start event that arrives meanwhile is folded into it.
func (w *ParentWatch) begin(parent, trigger string) bool {
	w.mu.Lock()
	if w.active[parent] {
		w.mu.Unlock()
		return false
	}
	w.active[parent] = true
	w.mu.Unlock()
	safeGo("parent-watch", func() {
		ctx := context.Background()
		for {
			w.mu.Lock()
			seen := w.starts[parent]
			w.mu.Unlock()
			w.pass(ctx, parent, trigger)
			w.mu.Lock()
			again := w.starts[parent] != seen
			if !again {
				delete(w.active, parent)
				delete(w.starts, parent)
			}
			w.mu.Unlock()
			if !again {
				return
			}
			trigger = "start"
		}
	})
	return true
}

// waitReady waits until the parent is ready for its dependents: healthy if
// it has a healthcheck, else a fixed time. Starts that come in meanwhile
// make it wait again, up to twice the health timeout in all.
func (w *ParentWatch) waitReady(ctx context.Context, run *ParentRun, s parentWatchSettings) {
	parent := run.Parent
	deadline := time.Now().Add(2 * s.healthTimeout)
	folded := 0
	for {
		w.mu.Lock()
		seen := w.starts[parent]
		w.mu.Unlock()
		w.waitOnce(ctx, run, s)
		w.mu.Lock()
		more := w.starts[parent] - seen
		w.mu.Unlock()
		if more <= 0 {
			break
		}
		folded += more
		if time.Now().After(deadline) {
			w.logf("warn", "%s keeps restarting, going ahead without waiting any longer", parent)
			break
		}
		w.logf("info", "%s started again while Constat waited, waiting once more", parent)
	}
	if folded > 0 {
		times := "times"
		if folded == 1 {
			times = "time"
		}
		w.step(run, ParentStep{State: "ok", Text: fmt.Sprintf("%s started %d more %s", parent, folded, times), Note: "Handled in this pass"})
	}
}

func (w *ParentWatch) waitOnce(ctx context.Context, run *ParentRun, s parentWatchSettings) {
	parent := run.Parent
	info, err := w.u.docker.ContainerInspect(ctx, parent)
	if err != nil || info.State == nil {
		return
	}
	if info.State.Health == nil {
		secs := int(s.fixedWait.Seconds())
		i := w.step(run, ParentStep{State: "busy", Text: fmt.Sprintf("Waiting %d s for %s", secs, parent), Note: "It has no healthcheck"})
		w.sleep(ctx, s.fixedWait)
		w.setStep(run, i, ParentStep{State: "ok", Text: fmt.Sprintf("Waited %d s for %s", secs, parent), Note: "It has no healthcheck"})
		return
	}
	limit := int(s.healthTimeout.Seconds())
	i := w.step(run, ParentStep{State: "busy", Text: "Waiting for " + parent + " to be healthy", Note: fmt.Sprintf("At most %d s", limit)})
	start := time.Now()
	for time.Since(start) < s.healthTimeout {
		info, err = w.u.docker.ContainerInspect(ctx, parent)
		if err != nil || info.State == nil || !info.State.Running {
			w.setStep(run, i, ParentStep{State: "warn", Text: parent + " stopped while Constat waited"})
			return
		}
		if info.State.Health != nil && info.State.Health.Status == container.Healthy {
			w.setStep(run, i, ParentStep{State: "ok", Text: parent + " is healthy", Note: fmt.Sprintf("After %d s", int(time.Since(start).Seconds()))})
			return
		}
		if !w.sleep(ctx, 2*time.Second) {
			return
		}
	}
	health := "unknown"
	if info.State != nil && info.State.Health != nil {
		health = info.State.Health.Status
	}
	w.logf("warn", "%s is not healthy after %d s, going ahead", parent, limit)
	w.setStep(run, i, ParentStep{State: "warn", Text: fmt.Sprintf("%s is not healthy after %d s", parent, limit), Note: "Going ahead anyway (" + health + ")"})
}

// pass gives a parent's dependents their network back.
func (w *ParentWatch) pass(ctx context.Context, parent, trigger string) {
	s := w.settings()
	if trigger != "manual" && (!s.enabled || s.skip[parent]) {
		return
	}
	if w.cnafMasters(ctx)[parent] {
		w.logf("info", "%s is looked after by ContainerNetwork AutoFix, leaving it", parent)
		return
	}
	run := &ParentRun{Parent: parent, Trigger: trigger, At: time.Now().UTC(), State: "running"}
	w.mu.Lock()
	w.current[parent] = run
	w.mu.Unlock()
	switch trigger {
	case "start":
		w.logf("info", "%s started", parent)
		w.waitReady(ctx, run, s)
	case "manual":
		w.logf("info", "%s: Repair now", parent)
	case "startup":
		w.logf("info", "%s: checking what broke while Constat was not running", parent)
	}

	waitIdx := -1
	err := w.u.runRepair(ctx, parent, func() {
		waitIdx = w.step(run, ParentStep{State: "busy", Text: "Waiting for an update to finish"})
	}, func(ctx context.Context) {
		if waitIdx >= 0 {
			w.setStep(run, waitIdx, ParentStep{State: "ok", Text: "Waited for an update to finish"})
		}
		done := map[string]bool{}
		for round := 0; round < 3; round++ {
			parents, err := w.Status(ctx)
			if err != nil {
				run.Error = err.Error()
				return
			}
			var p *ParentStatus
			for i := range parents {
				if parents[i].Name == parent {
					p = &parents[i]
				}
			}
			if p == nil || !p.Running {
				if round == 0 {
					run.Error = parent + " is not running"
					w.step(run, ParentStep{State: "error", Text: parent + " is not running", Note: "Its containers are handled when it starts"})
				}
				return
			}
			var todo, left []DependentStatus
			for _, d := range p.Dependents {
				if d.Action == "" || done[d.Name] {
					continue
				}
				if d.Action == actStart && d.Status == pwStopped && !s.startStopped {
					left = append(left, d)
					continue
				}
				todo = append(todo, d)
			}
			var names []string
			for _, d := range todo {
				names = append(names, d.Name)
			}
			switch {
			case len(todo) == 0 && round == 0:
				w.step(run, ParentStep{State: "ok", Text: "Nothing to fix", Note: "Every container is in " + parent + "'s network"})
				w.logf("ok", "%s: nothing to fix", parent)
			case len(todo) > 0 && round == 0:
				w.step(run, ParentStep{State: "ok", Text: fmt.Sprintf("Found %d %s to fix", len(todo), plural(len(todo), "container", "containers")), Note: strings.Join(names, ", ")})
				w.logf("info", "%s: %s lost the network", parent, strings.Join(names, ", "))
			case len(todo) > 0:
				w.step(run, ParentStep{State: "ok", Text: fmt.Sprintf("Found %d more after %s changed again", len(todo), parent), Note: strings.Join(names, ", ")})
			}
			for _, d := range left {
				if done[d.Name] {
					continue
				}
				done[d.Name] = true
				w.step(run, ParentStep{State: "skip", Target: d.Name, Text: "Left stopped", Note: "It was stopped before"})
			}
			for _, d := range todo {
				done[d.Name] = true
				i := w.step(run, ParentStep{State: "busy", Target: d.Name, Text: busyText(d, parent)})
				res := w.fix(ctx, p, d)
				st := resultStep(d, res, parent)
				st.Target = d.Name
				w.setStep(run, i, st)
				level := "ok"
				if st.State == "error" || st.State == "warn" {
					level = "error"
				}
				w.logf(level, "%s: %s: %s%s", parent, d.Name, strings.ToLower(st.Text[:1])+st.Text[1:], noteSuffix(st.Note))
				w.mu.Lock()
				run.Results = append(run.Results, res)
				w.mu.Unlock()
			}
			// The parent may have been rebuilt or restarted once more while
			// this ran (an update can start it twice), which leaves new
			// dependents behind. Look again until nothing is left.
			if len(todo) == 0 {
				return
			}
		}
	})
	if err != nil {
		run.Error = err.Error()
		w.step(run, ParentStep{State: "error", Text: "Could not start", Note: err.Error()})
		w.logf("error", "%s: %v", parent, err)
	}

	w.mu.Lock()
	run.Finished = time.Now().UTC()
	run.State = "nothing"
	if len(run.Results) > 0 {
		run.State = "ok"
	}
	for _, r := range run.Results {
		if r.Outcome != RecreateDone {
			run.State = "problem"
		}
	}
	if run.Error != "" {
		run.State = "problem"
	}
	delete(w.current, parent)
	w.mem.Runs = append(w.mem.Runs, *run)
	if len(w.mem.Runs) > pwRunsKept {
		w.mem.Runs = w.mem.Runs[len(w.mem.Runs)-pwRunsKept:]
	}
	w.save()
	final := *run
	w.mu.Unlock()
	if len(final.Results) > 0 || final.Error != "" {
		w.report(final)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func noteSuffix(note string) string {
	if note == "" {
		return ""
	}
	// Lower-case the first letter unless it starts a name like CNAF.
	if len(note) > 1 && note[0] >= 'A' && note[0] <= 'Z' && note[1] >= 'a' && note[1] <= 'z' {
		note = strings.ToLower(note[:1]) + note[1:]
	}
	return " (" + note + ")"
}

func busyText(d DependentStatus, parent string) string {
	switch d.Action {
	case actRestart:
		return "Restarting"
	case actStart:
		return "Starting"
	case actRecreate:
		return "Recreating on the new " + parent
	}
	return "Working"
}

// resultStep describes what fixing a dependent came to.
func resultStep(d DependentStatus, res RecreateResult, parent string) ParentStep {
	switch res.Outcome {
	case RecreateDone:
		switch {
		case d.Action == actRestart:
			return ParentStep{State: "ok", Text: "Restarted", Note: "Back in " + parent + "'s network"}
		case d.Action == actStart:
			return ParentStep{State: "ok", Text: "Started", Note: d.Reason}
		case res.Stopped:
			return ParentStep{State: "ok", Text: "Recreated, left stopped as it was"}
		default:
			return ParentStep{State: "ok", Text: "Recreated", Note: "On the new " + parent}
		}
	case RecreateRolledBack:
		return ParentStep{State: "error", Text: "Not recreated, the old container is back", Note: res.Error}
	case RecreateRefused:
		return ParentStep{State: "error", Text: "Left alone", Note: res.Error}
	case RecreateUnchanged:
		return ParentStep{State: "skip", Text: "Nothing to do"}
	}
	return ParentStep{State: "error", Text: "Failed", Note: res.Error}
}

// fix does what one dependent needs.
func (w *ParentWatch) fix(ctx context.Context, p *ParentStatus, d DependentStatus) RecreateResult {
	rec := w.u.rec
	quiet := func(name string) {
		if rec.suppress != nil {
			rec.suppress(name, 3*time.Minute)
		}
	}
	switch d.Action {
	case actRestart:
		quiet(d.Name)
		res := rec.rejoin(ctx, dependent{id: d.id, name: d.Name, running: true})
		if res.Outcome != RecreateFailed {
			res.Outcome = RecreateDone
		}
		return res
	case actStart:
		quiet(d.Name)
		res := RecreateResult{Name: d.Name, OldID: d.id, Outcome: RecreateDone}
		sctx, cancel := context.WithTimeout(ctx, dockerTimeout)
		err := w.u.docker.ContainerStart(sctx, d.id, container.StartOptions{})
		cancel()
		if err != nil {
			res.Outcome, res.Error = RecreateFailed, "start: "+err.Error()
		}
		return res
	case actRecreate:
		info, err := w.u.docker.ContainerInspect(ctx, d.id)
		start := err == nil && info.State != nil && (info.State.Running || startWasBlocked(info.State) || w.settings().startStopped)
		return rec.RecreateWithDependents(ctx, RecreateRequest{
			Name:    d.Name,
			Start:   start,
			Repoint: map[string]string{d.target: p.ID},
		})
	}
	return RecreateResult{Name: d.Name, Outcome: RecreateUnchanged}
}

// report puts a pass in Events and sends the notifications.
func (w *ParentWatch) report(run ParentRun) {
	title, text, ok := parentRunMessage(run)
	// Events gets one line: "qBit: network back; sabnzbd: network back".
	var parts []string
	for _, l := range strings.Split(text, "\n")[1:] {
		parts = append(parts, strings.TrimPrefix(l, "- "))
	}
	detail := strings.Join(parts, "; ")
	action := "network-repaired"
	if !ok {
		action = "network-repair-failed"
	}
	w.app.events.Add(Event{Timestamp: time.Now(), Container: run.Parent, Type: "network", Action: action, Detail: detail})
	notifyUpdate(title, text, ok)
}

func parentRunMessage(run ParentRun) (title, text string, ok bool) {
	ok = run.Error == ""
	var lines []string
	for _, r := range run.Results {
		switch r.Outcome {
		case RecreateDone:
			lines = append(lines, "- "+r.Name+": network back")
		default:
			ok = false
			msg := r.Error
			if msg == "" {
				msg = string(r.Outcome)
			}
			lines = append(lines, "- "+r.Name+": "+msg)
		}
	}
	if run.Error != "" {
		lines = append(lines, run.Error)
	}
	title = "Network repaired: " + run.Parent
	if !ok {
		title = "Network repair needs a look: " + run.Parent
	}
	return title, "These containers use the network of " + run.Parent + ":\n" + strings.Join(lines, "\n"), ok
}

// ---- API ----

func (app *App) handleParentWatch(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	parents, err := app.parentWatch.Status(ctx)
	if err != nil {
		writeError(w, 500, "Cannot read the containers: "+err.Error())
		return
	}
	s := app.parentWatch.settings()
	writeJSON(w, map[string]any{
		"enabled": s.enabled,
		"parents": parents,
		"runs":    app.parentWatch.Runs(""),
	})
}

func (app *App) handleParentRepair(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := app.parentWatch.Repair(r.Context(), name); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, map[string]any{"started": true})
}

func (app *App) handleParentLog(w http.ResponseWriter, r *http.Request) {
	lines := app.parentWatch.Log()
	if lines == nil {
		lines = []ParentLogLine{}
	}
	writeJSON(w, map[string]any{"lines": lines})
}
