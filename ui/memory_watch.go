package main

// Memory watch: per-container rules that warn about, or restart, a
// container whose memory stays above a limit for a set time. A rule
// compares either process memory (anon + shmem) or the total that docker
// stats shows. The figure is read every poll interval; the limit has to
// be exceeded on every poll for the whole duration before anything
// happens, so a short peak does not count.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
)

const (
	memStatePath       = "/config/memory-watch.json"
	memDefaultPoll     = 30 * time.Second
	memDefaultDuration = 300 * time.Second
	memDefaultPeriod   = 24 * time.Hour
	memStopTimeout     = 30
)

type memRule struct {
	MemoryWatchEntry
	idx         int
	limit       uint64
	duration    time.Duration
	maxRestarts int
	period      time.Duration
	process     bool
}

// key identifies a rule's state; editing the rule starts it afresh.
func (r memRule) key() string {
	return strings.Join([]string{r.Name, r.Limit, r.Action, r.Duration, r.Metric}, "|")
}

// parseMemLimit reads a limit like 512m, 1.5g or 25G as bytes.
func parseMemLimit(s string) (uint64, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, s[:len(s)-1]
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, s[:len(s)-1]
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, s[:len(s)-1]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return uint64(v * mult), true
}

// rule checks an entry and fills in the defaults.
func (e MemoryWatchEntry) rule(defDuration time.Duration) (memRule, error) {
	r := memRule{MemoryWatchEntry: e, duration: defDuration, period: memDefaultPeriod, process: e.Metric == "process"}
	if !validContainerName.MatchString(e.Name) {
		return r, fmt.Errorf("container name %q is not valid", e.Name)
	}
	lim, ok := parseMemLimit(e.Limit)
	if !ok {
		return r, fmt.Errorf("limit for %s must be a size like 512m or 2g", e.Name)
	}
	r.limit = lim
	switch e.Action {
	case "notify":
		r.Action = "warn"
	case "warn", "restart", "warn-restart":
	default:
		return r, fmt.Errorf("action for %s must be warn, restart or warn-restart", e.Name)
	}
	if e.Metric != "" && e.Metric != "process" && e.Metric != "total" {
		return r, fmt.Errorf("measure for %s must be process or total", e.Name)
	}
	if e.Duration != "" {
		n, err := strconv.Atoi(e.Duration)
		if err != nil || n <= 0 {
			return r, fmt.Errorf("duration for %s must be a number of seconds above 0", e.Name)
		}
		r.duration = time.Duration(n) * time.Second
	}
	if e.MaxTriggers != "" {
		n, err := strconv.Atoi(e.MaxTriggers)
		if err != nil || n < 0 {
			return r, fmt.Errorf("max restarts for %s must be 0 or more", e.Name)
		}
		r.maxRestarts = n
	}
	if e.MaxWindow != "" {
		p := e.MaxWindow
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

type memState struct {
	since     time.Time // first poll above the limit, zero when below
	last      time.Time // last warning or restart in this spell
	warned    bool      // warn-restart: the warning has gone out
	busy      bool      // a restart or stop is under way
	startedAt string    // container start time, to notice restarts from elsewhere
	usage     uint64
}

func (s *memState) reset() {
	s.since, s.last, s.warned = time.Time{}, time.Time{}, false
}

type memDocker interface {
	ContainerRestart(ctx context.Context, id string, opts container.StopOptions) error
	ContainerStop(ctx context.Context, id string, opts container.StopOptions) error
}

// memReading is one container's memory right now.
type memReading struct {
	total, process uint64
	startedAt      string
}

// MemoryWatch runs the MEMORY_WATCH rules.
type MemoryWatch struct {
	docker memDocker
	// read returns a running container's memory.
	read func(name string) (memReading, bool)
	// skip reports containers that are being updated or repaired.
	skip      func(name string) bool
	suppress  func(name string, d time.Duration)
	emit      func(Event)
	notify    func(kind string, r memRule, usage uint64, elapsed time.Duration, text string)
	setStatus func(name, status string)
	now       func() time.Time
	path      string

	mu       sync.Mutex
	rules    []memRule
	bad      map[int]string
	paused   bool
	poll     time.Duration
	lastPoll time.Time
	cfgStamp time.Time
	state    map[string]*memState
	restarts map[string][]time.Time // by rule key, kept across restarts of Constat
}

func NewMemoryWatch(app *App) *MemoryWatch {
	w := &MemoryWatch{
		docker: app.docker,
		read:   app.stats.RunningMem,
		skip: func(name string) bool {
			u := app.updater
			return u != nil && (u.Works(name) || u.quiet.muted(name))
		},
		suppress:  app.restartManager.Suppress,
		emit:      app.events.Add,
		notify:    notifyMemory,
		setStatus: app.stats.SetContainerStatus,
		now:       time.Now,
		path:      memStatePath,
	}
	w.init()
	// Left behind by the shell version of memory watch.
	os.Remove("/config/mem_trigger_counts.json")
	return w
}

func (w *MemoryWatch) init() {
	w.state = make(map[string]*memState)
	w.restarts = make(map[string][]time.Time)
	w.bad = make(map[int]string)
	w.poll = memDefaultPoll
	var saved struct {
		Restarts map[string][]time.Time `json:"restarts"`
	}
	if b, err := os.ReadFile(w.path); err == nil && json.Unmarshal(b, &saved) == nil && saved.Restarts != nil {
		w.restarts = saved.Restarts
	}
}

// SetRules replaces the rules and settings (from constat.conf).
func (w *MemoryWatch) SetRules(entries []MemoryWatchEntry, paused bool, poll, defDuration time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if poll <= 0 {
		poll = memDefaultPoll
	}
	if defDuration <= 0 {
		defDuration = memDefaultDuration
	}
	w.rules, w.bad, w.paused, w.poll = nil, make(map[int]string), paused, poll
	keep := make(map[string]bool)
	for i, e := range entries {
		r, err := e.rule(defDuration)
		if err != nil {
			w.bad[i] = err.Error()
			log.Printf("Memory watch: rule %d skipped: %v", i, err)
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
	for k := range w.restarts {
		if !keep[k] {
			delete(w.restarts, k)
		}
	}
}

// reload reads constat.conf again when it changed.
func (w *MemoryWatch) reload() {
	fi, err := os.Stat(configPath)
	if err != nil || fi.ModTime().Equal(w.cfgStamp) {
		return
	}
	cfg, err := ReadConfig(configPath)
	if err != nil {
		return
	}
	w.cfgStamp = fi.ModTime()
	secs := func(s string) time.Duration {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n <= 0 {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	w.SetRules(cfg.MemoryWatch, cfg.MemoryPaused == "true", secs(cfg.MemoryPollInterval), secs(cfg.MemoryDefaultDuration))
	log.Printf("Memory watch: %d rules, paused=%v, poll %s", len(cfg.MemoryWatch), cfg.MemoryPaused == "true", w.poll)
}

func (w *MemoryWatch) Run(ctx context.Context) {
	w.reload()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.reload()
			w.mu.Lock()
			// A second early is close enough; the ticker is not exact.
			due := w.now().Sub(w.lastPoll) >= w.poll-time.Second
			w.mu.Unlock()
			if due {
				w.tick()
			}
		}
	}
}

// tick reads memory once and acts on every rule.
func (w *MemoryWatch) tick() {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastPoll = now
	if w.paused {
		for _, s := range w.state {
			if !s.busy {
				s.reset()
			}
		}
		return
	}
	for _, r := range w.rules {
		s := w.state[r.key()]
		if s == nil {
			s = &memState{}
			w.state[r.key()] = s
		}
		if s.busy {
			continue
		}
		m, running := w.read(r.Name)
		if !running || w.skip(r.Name) {
			// Stopped, gone or being updated: start over when it is back.
			s.reset()
			s.usage, s.startedAt = 0, ""
			continue
		}
		if s.startedAt != "" && m.startedAt != s.startedAt {
			s.reset() // restarted by someone else
		}
		s.startedAt = m.startedAt
		usage := m.total
		if r.process {
			usage = m.process
		}
		s.usage = usage
		if usage >= r.limit {
			if s.since.IsZero() {
				s.since = now
				log.Printf("Memory watch: %s above %s (%s)", r.Name, memLimitText(r), formatBytesIEC(usage))
			}
			elapsed := now.Sub(s.since)
			if elapsed >= r.duration && (s.last.IsZero() || now.Sub(s.last) >= r.duration) {
				w.act(r, s, usage, elapsed, now)
			}
			continue
		}
		if !s.since.IsZero() {
			elapsed := now.Sub(s.since)
			if !s.last.IsZero() {
				text := fmt.Sprintf("Back to %s, below %s after %s", usageText(r, usage), formatBytesIEC(r.limit), durText(elapsed))
				w.say(r, "recovered", usage, elapsed, text)
			} else {
				log.Printf("Memory watch: %s back below %s after %s", r.Name, memLimitText(r), durText(elapsed))
			}
			s.reset()
		}
	}
}

// act warns, restarts or stops. Called with w.mu held.
func (w *MemoryWatch) act(r memRule, s *memState, usage uint64, elapsed time.Duration, now time.Time) {
	high := fmt.Sprintf("%s, limit %s, above it for %s", usageText(r, usage), formatBytesIEC(r.limit), durText(elapsed))
	switch {
	case r.Action == "warn":
		s.last = now
		w.say(r, "warn", usage, elapsed, "Warning: "+high)
		return
	case r.Action == "warn-restart" && !s.warned:
		s.last, s.warned = now, true
		w.say(r, "warn", usage, elapsed, "Warning: "+high+". Restarts it if it is still above the limit in "+durText(r.duration)+".")
		return
	}

	key := r.key()
	cut := now.Add(-r.period)
	var kept []time.Time
	for _, t := range w.restarts[key] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if r.maxRestarts > 0 && len(kept) >= r.maxRestarts {
		delete(w.restarts, key)
		w.save()
		s.reset()
		s.busy = true
		text := fmt.Sprintf("Stopped after %s within %s: %s", fmt.Sprintf("%d %s", r.maxRestarts, plural(r.maxRestarts, "memory restart", "memory restarts")), periodText(r.period), high)
		w.say(r, "stopped", usage, elapsed, text)
		if w.setStatus != nil {
			w.setStatus(r.Name, "stopped-mem")
		}
		safeGo("mem-stop", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := w.docker.ContainerStop(ctx, r.Name, containerStopOptions(memStopTimeout)); err != nil {
				log.Printf("Memory watch: stopping %s failed: %v", r.Name, err)
			}
			w.mu.Lock()
			s.busy = false
			w.mu.Unlock()
		})
		return
	}
	w.restarts[key] = append(kept, now)
	w.save()
	s.reset()
	s.busy = true
	w.say(r, "restart", usage, elapsed, "Restarted: "+high)
	safeGo("mem-restart", func() {
		if w.suppress != nil {
			// The health engine should not count this restart.
			w.suppress(r.Name, 3*time.Minute)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		err := w.docker.ContainerRestart(ctx, r.Name, containerStopOptions(memStopTimeout))
		w.mu.Lock()
		s.busy = false
		s.startedAt = ""
		w.mu.Unlock()
		if err != nil {
			log.Printf("Memory watch: restarting %s failed: %v", r.Name, err)
			w.emit(Event{Timestamp: w.now(), Container: r.Name, Type: "memory", Action: "restart-failed", Detail: err.Error()})
		}
	})
}

// say logs, records an event and notifies. Called with w.mu held.
func (w *MemoryWatch) say(r memRule, kind string, usage uint64, elapsed time.Duration, text string) {
	log.Printf("Memory watch: %s: %s", r.Name, text)
	if w.emit != nil {
		w.emit(Event{Timestamp: w.now(), Container: r.Name, Type: "memory", Action: kind, Detail: text})
	}
	if w.notify != nil {
		n := w.notify
		safeGo("mem-notify", func() { n(kind, r, usage, elapsed, text) })
	}
}

func (w *MemoryWatch) save() {
	if w.path == "" {
		return
	}
	b, _ := json.Marshal(map[string]any{"restarts": w.restarts})
	if err := atomicWriteFile(w.path, b, 0600); err != nil {
		log.Printf("Memory watch: saving state failed: %v", err)
		return
	}
	os.Chown(w.path, 99, 100)
}

// Triggers returns each rule's state for the web UI, keyed "name:index".
func (w *MemoryWatch) Triggers() map[string]*MemTriggerCount {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	out := make(map[string]*MemTriggerCount, len(w.rules))
	for _, r := range w.rules {
		t := &MemTriggerCount{Name: r.Name, Max: r.maxRestarts, Duration: int(r.duration / time.Second)}
		for _, at := range w.restarts[r.key()] {
			if now.Sub(at) < r.period {
				t.Count++
			}
		}
		if s := w.state[r.key()]; s != nil {
			if !s.since.IsZero() {
				t.Since = s.since.UnixMilli()
			}
			if !s.last.IsZero() {
				t.Last = s.last.UnixMilli()
			}
			t.Warned, t.Busy = s.warned, s.busy
		}
		out[fmt.Sprintf("%s:%d", r.Name, r.idx)] = t
	}
	for i, msg := range w.bad {
		out[fmt.Sprintf(":%d", i)] = &MemTriggerCount{Problem: msg}
	}
	return out
}

// ---- wording ----

func memLimitText(r memRule) string {
	return formatBytesIEC(r.limit) + " " + metricWord(r)
}

func metricWord(r memRule) string {
	if r.process {
		return "process memory"
	}
	return "total memory"
}

func usageText(r memRule, usage uint64) string {
	return formatBytesIEC(usage) + " " + metricWord(r)
}

// formatBytesIEC formats like the old script: 2 decimals for GiB,
// 1 for MiB, none for KiB.
func formatBytesIEC(b uint64) string {
	switch {
	case b == 0:
		return "0 B"
	case b >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	default:
		return fmt.Sprintf("%.0f KiB", float64(b)/(1<<10))
	}
}

// durText formats like the old script: 1h 5m, 5m 0s, 40s.
func durText(d time.Duration) string {
	secs := int(d.Round(time.Second) / time.Second)
	switch {
	case secs >= 3600:
		return fmt.Sprintf("%dh %dm", secs/3600, secs%3600/60)
	case secs >= 60:
		return fmt.Sprintf("%dm %ds", secs/60, secs%60)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

// notifyMemory sends a memory watch message to the health webhook and
// Gotify, in the same shape the script used.
func notifyMemory(kind string, r memRule, usage uint64, elapsed time.Duration, text string) {
	cfg, err := ReadConfig(configPath)
	if err != nil || cfg == nil {
		return
	}
	bot := cfg.BotName
	if bot == "" {
		bot = "Constat"
	}
	title, colorHex, prio := "Memory Warning", cfg.ColorMemoryWarn, 5
	switch kind {
	case "restart":
		title, colorHex, prio = "Memory Restart", cfg.ColorMemoryCrit, 8
	case "stopped":
		title, colorHex, prio = "Memory Alert, container stopped", cfg.ColorMemoryCrit, 8
	case "recovered":
		title, colorHex, prio = "Memory Recovered", cfg.ColorRecovered, 3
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
					{"name": "Usage / Limit", "value": usageText(r, usage) + " / " + formatBytesIEC(r.limit), "inline": true},
					{"name": "Exceeded for", "value": durText(elapsed), "inline": true},
					{"name": "Action", "value": text, "inline": false},
				},
				"footer":    map[string]string{"text": fmt.Sprintf("Constat v%s by ProphetSe7en", Version)},
				"timestamp": time.Now().UTC().Format(time.RFC3339),
			}},
		}
		body, _ := json.Marshal(payload)
		if resp, err := sharedNotifyClient.Post(cfg.WebhookHealth, "application/json", bytes.NewReader(body)); err != nil {
			log.Printf("Discord memory watch: send failed: %v", err)
		} else {
			resp.Body.Close()
		}
	}
	sendGotifyMessage(fmt.Sprintf("%s: %s", bot, title), fmt.Sprintf("**%s**: %s", r.Name, text), prio)
}
