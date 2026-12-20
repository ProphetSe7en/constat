package main

// CPU watch: per-container rules that warn about, or restart, a container
// whose CPU use stays high. The threshold is in cores (one core = 100 % in
// docker stats), so "above 0.9 for 15 minutes" catches a process stuck in a
// loop on one core however many cores the server has. The figure compared
// is the average over the rule's window, so short bursts do not count.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
)

const (
	cpuStatePath     = "/config/cpu-watch.json"
	cpuSampleEvery   = 10 * time.Second
	cpuDefaultWindow = 15 * time.Minute
	cpuDefaultPeriod = 24 * time.Hour
	cpuStopTimeout   = 30
)

type cpuRule struct {
	CPUWatchEntry
	idx         int
	cores       float64
	window      time.Duration
	maxRestarts int
	period      time.Duration
}

// key identifies a rule's state; editing the rule starts it afresh.
func (r cpuRule) key() string {
	return strings.Join([]string{r.Name, r.Cores, r.Action, r.Window}, "|")
}

// rule checks an entry and fills in the defaults.
func (e CPUWatchEntry) rule() (cpuRule, error) {
	r := cpuRule{CPUWatchEntry: e, window: cpuDefaultWindow, period: cpuDefaultPeriod}
	if !validContainerName.MatchString(e.Name) {
		return r, fmt.Errorf("container name %q is not valid", e.Name)
	}
	c, err := strconv.ParseFloat(strings.TrimSpace(e.Cores), 64)
	if err != nil || c <= 0 || c > 4096 || math.IsNaN(c) {
		return r, fmt.Errorf("cores for %s must be a number above 0, like 0.9 or 4", e.Name)
	}
	r.cores = c
	switch e.Action {
	case "warn", "restart", "warn-restart":
	default:
		return r, fmt.Errorf("action for %s must be warn, restart or warn-restart", e.Name)
	}
	if e.Window != "" {
		m, err := strconv.Atoi(e.Window)
		if err != nil || m < 1 || m > 1440 {
			return r, fmt.Errorf("window for %s must be 1 to 1440 minutes", e.Name)
		}
		r.window = time.Duration(m) * time.Minute
	}
	if e.MaxRestarts != "" {
		n, err := strconv.Atoi(e.MaxRestarts)
		if err != nil || n < 0 {
			return r, fmt.Errorf("max restarts for %s must be 0 or more", e.Name)
		}
		r.maxRestarts = n
	}
	if e.Period != "" {
		p := e.Period
		if _, err := strconv.Atoi(p); err == nil {
			p += "h"
		}
		d, err := time.ParseDuration(p)
		if err != nil || d <= 0 {
			return r, fmt.Errorf("period for %s must be a time like 24h", e.Name)
		}
		r.period = d
	}
	return r, nil
}

// problem returns what is wrong with the entry, or "".
func (e CPUWatchEntry) problem() string {
	if _, err := e.rule(); err != nil {
		return err.Error()
	}
	return ""
}

type cpuSample struct {
	at    time.Time
	cores float64
}

type cpuState struct {
	samples []cpuSample
	since   time.Time // start of the current unbroken run of samples
	now     float64
	avg     float64
	full    bool
	acted   bool // warned or restarted in this high spell
	warned  bool // warn-restart: the warning has gone out
	busy    bool // a restart is under way
}

func (s *cpuState) reset() {
	s.samples, s.since, s.full, s.avg = nil, time.Time{}, false, 0
}

type cpuDocker interface {
	ContainerRestart(ctx context.Context, id string, opts container.StopOptions) error
	ContainerStop(ctx context.Context, id string, opts container.StopOptions) error
	ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error)
}

// CPUWatch runs the CPU_WATCH rules.
type CPUWatch struct {
	docker   cpuDocker
	hostCPUs int
	// sample returns a running container's CPU use (docker stats scale).
	sample func(name string) (float64, bool)
	// skip reports containers that are being updated or repaired.
	skip     func(name string) bool
	suppress func(name string, d time.Duration)
	emit     func(Event)
	notify   func(kind string, r cpuRule, avg float64, text string)
	now      func() time.Time
	path     string

	mu       sync.Mutex
	rules    []cpuRule
	bad      map[int]string // index -> what is wrong with that entry
	paused   bool
	cfgStamp time.Time
	state    map[string]*cpuState
	restarts map[string][]time.Time // by container name, kept across restarts of Constat
	limits   map[string]cpuLimit
}

type cpuLimit struct {
	at    time.Time
	cores float64
}

func NewCPUWatch(app *App) *CPUWatch {
	w := &CPUWatch{
		docker:   app.docker,
		hostCPUs: app.stats.hostCPUs,
		sample:   app.stats.RunningCPU,
		skip: func(name string) bool {
			u := app.updater
			return u != nil && (u.Works(name) || u.quiet.muted(name))
		},
		suppress: app.restartManager.Suppress,
		emit:     app.events.Add,
		notify:   notifyCPU,
		now:      time.Now,
		path:     cpuStatePath,
	}
	w.init()
	return w
}

func (w *CPUWatch) init() {
	w.state = make(map[string]*cpuState)
	w.restarts = make(map[string][]time.Time)
	w.limits = make(map[string]cpuLimit)
	w.bad = make(map[int]string)
	var saved struct {
		Restarts map[string][]time.Time `json:"restarts"`
	}
	if b, err := os.ReadFile(w.path); err == nil && json.Unmarshal(b, &saved) == nil && saved.Restarts != nil {
		w.restarts = saved.Restarts
	}
}

// SetRules replaces the rules (from constat.conf).
func (w *CPUWatch) SetRules(entries []CPUWatchEntry, paused bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rules, w.bad, w.paused = nil, make(map[int]string), paused
	keep := make(map[string]bool)
	for i, e := range entries {
		r, err := e.rule()
		if err != nil {
			w.bad[i] = err.Error()
			log.Printf("CPU watch: rule %d skipped: %v", i, err)
			continue
		}
		r.idx = i
		w.rules = append(w.rules, r)
		keep[r.key()] = true
	}
	for k := range w.state {
		if !keep[k] {
			delete(w.state, k)
		}
	}
}

// reload reads constat.conf again when it changed.
func (w *CPUWatch) reload() {
	fi, err := os.Stat(configPath)
	if err != nil || fi.ModTime().Equal(w.cfgStamp) {
		return
	}
	cfg, err := ReadConfig(configPath)
	if err != nil {
		return
	}
	w.cfgStamp = fi.ModTime()
	w.SetRules(cfg.CPUWatch, cfg.CPUPaused == "true")
}

func (w *CPUWatch) Run(ctx context.Context) {
	w.reload()
	t := time.NewTicker(cpuSampleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.reload()
			w.tick()
		}
	}
}

// tick takes one sample per watched container and acts on full windows.
func (w *CPUWatch) tick() {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	seen := make(map[string]float64)
	for _, r := range w.rules {
		s := w.state[r.key()]
		if s == nil {
			s = &cpuState{}
			w.state[r.key()] = s
		}
		if s.busy {
			continue
		}
		pct, done := seen[r.Name]
		if !done {
			var running bool
			pct, running = w.sample(r.Name)
			if !running || w.skip(r.Name) {
				pct = -1
			}
			seen[r.Name] = pct
		}
		if pct < 0 {
			// Stopped, gone or being updated: start over when it is back.
			s.reset()
			s.now, s.acted, s.warned = 0, false, false
			continue
		}
		cores := pct / 100
		s.now = cores
		if s.since.IsZero() {
			s.since = now
		}
		s.samples = append(s.samples, cpuSample{now, cores})
		cut := now.Add(-r.window)
		i := 0
		for i < len(s.samples) && s.samples[i].at.Before(cut) {
			i++
		}
		s.samples = s.samples[i:]
		var sum float64
		for _, x := range s.samples {
			sum += x.cores
		}
		s.avg = sum / float64(len(s.samples))
		s.full = now.Sub(s.since) >= r.window && len(s.samples) >= 3
		if !s.full || w.paused {
			continue
		}
		if s.avg >= r.cores {
			w.over(r, s, now)
		} else if s.acted {
			s.acted, s.warned = false, false
			text := fmt.Sprintf("Back to %s on average over %s", coresText(s.avg), minutesText(r.window))
			w.say(r, "recovered", s.avg, text)
		}
	}
}

// over handles a full window whose average is at or above the threshold.
// Called with w.mu held.
func (w *CPUWatch) over(r cpuRule, s *cpuState, now time.Time) {
	avg := s.avg
	high := fmt.Sprintf("%s on average over %s (limit %s)", coresText(avg), minutesText(r.window), coresText(r.cores))
	switch {
	case r.Action == "warn":
		if !s.acted {
			s.acted = true
			w.say(r, "warn", avg, "Warning: "+high)
		}
		return
	case r.Action == "warn-restart" && !s.warned:
		s.acted, s.warned = true, true
		s.reset() // another full window before the restart
		w.say(r, "warn", avg, "Warning: "+high+". Restarts it if it is still high after another "+minutesText(r.window)+".")
		return
	}

	// Restart, unless it has been restarted too often already.
	cut := now.Add(-r.period)
	var kept []time.Time
	for _, t := range w.restarts[r.Name] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if r.maxRestarts > 0 && len(kept) >= r.maxRestarts {
		delete(w.restarts, r.Name)
		w.save()
		s.reset()
		s.acted, s.warned, s.busy = false, false, true
		text := fmt.Sprintf("Stopped after %s within %s: %s", fmt.Sprintf("%d %s", r.maxRestarts, plural(r.maxRestarts, "CPU restart", "CPU restarts")), periodText(r.period), high)
		w.say(r, "stopped", avg, text)
		safeGo("cpu-stop", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := w.docker.ContainerStop(ctx, r.Name, containerStopOptions(cpuStopTimeout)); err != nil {
				log.Printf("CPU watch: stopping %s failed: %v", r.Name, err)
			}
			w.mu.Lock()
			s.busy = false
			w.mu.Unlock()
		})
		return
	}
	w.restarts[r.Name] = append(kept, now)
	w.save()
	s.acted, s.busy = true, true
	s.reset()
	w.say(r, "restart", avg, "Restarted: "+high)
	safeGo("cpu-restart", func() {
		if w.suppress != nil {
			// The health engine should not count this restart.
			w.suppress(r.Name, 3*time.Minute)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		err := w.docker.ContainerRestart(ctx, r.Name, containerStopOptions(cpuStopTimeout))
		w.mu.Lock()
		s.busy = false
		w.mu.Unlock()
		if err != nil {
			log.Printf("CPU watch: restarting %s failed: %v", r.Name, err)
			w.emit(Event{Timestamp: w.now(), Container: r.Name, Type: "cpu", Action: "restart-failed", Detail: err.Error()})
		}
	})
}

// say logs, records an event and notifies. Called with w.mu held; the
// notification itself goes out on its own goroutine.
func (w *CPUWatch) say(r cpuRule, kind string, avg float64, text string) {
	log.Printf("CPU watch: %s: %s", r.Name, text)
	if w.emit != nil {
		w.emit(Event{Timestamp: w.now(), Container: r.Name, Type: "cpu", Action: kind, Detail: text})
	}
	if w.notify != nil {
		n := w.notify
		safeGo("cpu-notify", func() { n(kind, r, avg, text) })
	}
}

func (w *CPUWatch) save() {
	if w.path == "" {
		return
	}
	b, _ := json.Marshal(map[string]any{"restarts": w.restarts})
	if err := atomicWriteFile(w.path, b, 0600); err != nil {
		log.Printf("CPU watch: saving state failed: %v", err)
		return
	}
	os.Chown(w.path, 99, 100)
}

// limitOf returns the container's CPU limit in cores (0 = none), from
// --cpus, a CPU quota or a cpuset. Cached for a minute.
func (w *CPUWatch) limitOf(ctx context.Context, name string) float64 {
	w.mu.Lock()
	l, ok := w.limits[name]
	w.mu.Unlock()
	if ok && w.now().Sub(l.at) < time.Minute {
		return l.cores
	}
	var cores float64
	if insp, err := w.docker.ContainerInspect(ctx, name); err == nil && insp.ContainerJSONBase != nil && insp.HostConfig != nil {
		cores = cpuLimitCores(insp.HostConfig.NanoCPUs, insp.HostConfig.CPUQuota, insp.HostConfig.CPUPeriod, insp.HostConfig.CpusetCpus)
	}
	w.mu.Lock()
	w.limits[name] = cpuLimit{at: w.now(), cores: cores}
	w.mu.Unlock()
	return cores
}

// cpuLimitCores works out the tightest of the CPU limits Docker knows.
func cpuLimitCores(nano, quota, period int64, cpuset string) float64 {
	var best float64
	take := func(c float64) {
		if c > 0 && (best == 0 || c < best) {
			best = c
		}
	}
	take(float64(nano) / 1e9)
	if quota > 0 {
		if period <= 0 {
			period = 100000
		}
		take(float64(quota) / float64(period))
	}
	take(float64(cpusetCount(cpuset)))
	return best
}

// cpusetCount counts the CPUs in a set like "0-3,8,10-11".
func cpusetCount(set string) int {
	n := 0
	for _, part := range strings.Split(set, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		a, b, isRange := strings.Cut(part, "-")
		lo, err1 := strconv.Atoi(a)
		if !isRange {
			if err1 == nil {
				n++
			}
			continue
		}
		hi, err2 := strconv.Atoi(b)
		if err1 == nil && err2 == nil && hi >= lo {
			n += hi - lo + 1
		}
	}
	return n
}

// ---- status for the web UI ----

type CPURuleStatus struct {
	Idx         int     `json:"idx"`
	Name        string  `json:"name"`
	Cores       float64 `json:"cores"`
	Action      string  `json:"action"`
	Window      int     `json:"window"` // seconds
	MaxRestarts int     `json:"maxRestarts"`
	Period      string  `json:"period"`
	Running     bool    `json:"running"`
	Now         float64 `json:"now"`     // cores, latest sample
	Average     float64 `json:"average"` // cores, over what has been collected
	Collected   int     `json:"collected"`
	Full        bool    `json:"full"`
	State       string  `json:"state"` // "", warned, restarting, acted
	Restarts    int     `json:"restarts"`
	LimitCores  float64 `json:"limitCores,omitempty"`
	Problem     string  `json:"problem,omitempty"`
}

type CPUWatchStatus struct {
	Paused   bool            `json:"paused"`
	HostCPUs int             `json:"hostCpus"`
	Rules    []CPURuleStatus `json:"rules"`
}

func (w *CPUWatch) Status(ctx context.Context) CPUWatchStatus {
	w.reload()
	w.mu.Lock()
	now := w.now()
	out := CPUWatchStatus{Paused: w.paused, HostCPUs: w.hostCPUs, Rules: []CPURuleStatus{}}
	for _, r := range w.rules {
		st := CPURuleStatus{Idx: r.idx, Name: r.Name, Cores: r.cores, Action: r.Action, Window: int(r.window / time.Second), MaxRestarts: r.maxRestarts, Period: periodText(r.period)}
		if s := w.state[r.key()]; s != nil {
			st.Running = !s.since.IsZero() || s.busy
			st.Now, st.Average, st.Full = s.now, s.avg, s.full
			if !s.since.IsZero() {
				st.Collected = int(math.Min(now.Sub(s.since).Seconds(), r.window.Seconds()))
			}
			switch {
			case s.busy:
				st.State = "restarting"
			case s.warned && r.Action == "warn-restart":
				st.State = "warned"
			case s.acted:
				st.State = "acted"
			}
		}
		for _, t := range w.restarts[r.Name] {
			if now.Sub(t) < r.period {
				st.Restarts++
			}
		}
		out.Rules = append(out.Rules, st)
	}
	for i, msg := range w.bad {
		out.Rules = append(out.Rules, CPURuleStatus{Idx: i, Problem: msg})
	}
	w.mu.Unlock()
	sort.Slice(out.Rules, func(i, j int) bool { return out.Rules[i].Idx < out.Rules[j].Idx })
	for i := range out.Rules {
		if out.Rules[i].Name != "" {
			out.Rules[i].LimitCores = w.limitOf(ctx, out.Rules[i].Name)
		}
	}
	return out
}

func (app *App) handleCPUWatch(w http.ResponseWriter, r *http.Request) {
	if app.cpuWatch == nil {
		writeJSON(w, CPUWatchStatus{Rules: []CPURuleStatus{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	writeJSON(w, app.cpuWatch.Status(ctx))
}

// ---- wording ----

func coresText(c float64) string {
	s := strconv.FormatFloat(c, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "1" {
		return "1 core"
	}
	return s + " cores"
}

func minutesText(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", m)
}

func periodText(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return d.String()
}

// notifyCPU sends a CPU watch message to the health webhook and Gotify,
// in the same shape as the memory watch messages.
func notifyCPU(kind string, r cpuRule, avg float64, text string) {
	cfg, err := ReadConfig(configPath)
	if err != nil || cfg == nil {
		return
	}
	bot := cfg.BotName
	if bot == "" {
		bot = "Constat"
	}
	title, colorHex, prio := "CPU Warning", cfg.ColorMemoryWarn, 5
	switch kind {
	case "restart":
		title, colorHex, prio = "CPU Restart", cfg.ColorMemoryCrit, 8
	case "stopped":
		title, colorHex, prio = "CPU Alert, container stopped", cfg.ColorMemoryCrit, 8
	case "recovered":
		title, colorHex, prio = "CPU Recovered", cfg.ColorRecovered, 3
	}
	color, perr := strconv.ParseInt(strings.TrimPrefix(colorHex, "#"), 16, 32)
	if perr != nil || colorHex == "" {
		color = 0xe67e22
	}
	if cfg.EnableDiscord == "true" && cfg.WebhookHealth != "" {
		payload := map[string]any{
			"username": bot,
			"embeds": []map[string]any{{
				"author": map[string]string{"name": fmt.Sprintf("⚠ %s: %s", bot, title)},
				"color":  color,
				"fields": []map[string]any{
					{"name": "Container", "value": r.Name, "inline": true},
					{"name": "Average / Limit", "value": coresText(avg) + " / " + coresText(r.cores), "inline": true},
					{"name": "Over", "value": minutesText(r.window), "inline": true},
					{"name": "Action", "value": text, "inline": false},
				},
				"footer":    map[string]string{"text": fmt.Sprintf("Constat v%s by ProphetSe7en", Version)},
				"timestamp": time.Now().UTC().Format(time.RFC3339),
			}},
		}
		body, _ := json.Marshal(payload)
		if resp, err := sharedNotifyClient.Post(cfg.WebhookHealth, "application/json", bytes.NewReader(body)); err != nil {
			log.Printf("Discord CPU watch: send failed: %v", err)
		} else {
			resp.Body.Close()
		}
	}
	sendGotifyMessage(fmt.Sprintf("%s: %s", bot, title), fmt.Sprintf("**%s**: %s", r.Name, text), prio)
}
