package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// updateMemoryPath keeps what has to outlive a restart of Constat.
const updateMemoryPath = "/config/auto-update.json"

// batchWait is how long a batch waits for something else to finish, such as
// image cleanup.
const batchWait = 30 * time.Minute

// States of a container in a batch. The others are RecreateOutcomes.
const (
	itemWaiting  = "waiting"
	itemUpdating = "updating"
	itemSkipped  = "skipped"
	// itemSelf: Constat itself, handed to the helper after the others. Its
	// result comes in a message of its own after the restart.
	itemSelf = "self"
)

// BatchItem is one container in a batch.
type BatchItem struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
}

// UpdateBatch is several containers updated one after the other.
type UpdateBatch struct {
	Scheduled  bool        `json:"scheduled"`
	Stopping   bool        `json:"stopping"`
	StartedAt  time.Time   `json:"startedAt"`
	FinishedAt *time.Time  `json:"finishedAt,omitempty"`
	Items      []BatchItem `json:"items"`
	// Skipped are the ones a scheduled run left alone, and why.
	Skipped []BatchItem `json:"skipped,omitempty"`
}

func (b *UpdateBatch) copy() *UpdateBatch {
	if b == nil {
		return nil
	}
	c := *b
	c.Items = append([]BatchItem{}, b.Items...) // never null in JSON
	return &c
}

// updateMemory is stored in updateMemoryPath.
type updateMemory struct {
	// Failed maps a container to the digest of the image that did not work,
	// so the schedule does not take it down again for the same one.
	Failed map[string]string `json:"failed"`
	// Last is the last scheduled run.
	Last *UpdateBatch `json:"last,omitempty"`
}

func loadUpdateMemory(path string) updateMemory {
	var m updateMemory
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed path
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Update: cannot read %s: %v", path, err)
	}
	if m.Failed == nil {
		m.Failed = make(map[string]string)
	}
	return m
}

// changeMemory changes what is remembered and saves it.
func (u *ContainerUpdater) changeMemory(change func(m *updateMemory)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	change(&u.memory)
	raw, err := json.MarshalIndent(u.memory, "", "  ")
	if err == nil {
		err = atomicWriteFile(updateMemoryPath, raw, 0664)
	}
	if err != nil {
		log.Printf("Update: cannot save %s: %v", updateMemoryPath, err)
		return
	}
	_ = os.Chown(updateMemoryPath, 99, 100)
}

// remember notes a version that did not work, and forgets it once one does.
func (u *ContainerUpdater) remember(res RecreateResult) {
	u.mu.Lock()
	_, known := u.memory.Failed[res.Name]
	u.mu.Unlock()
	switch res.Outcome {
	case RecreateRolledBack, RecreateFailed:
		if res.Digest != "" {
			u.changeMemory(func(m *updateMemory) { m.Failed[res.Name] = res.Digest })
		}
	case RecreateDone, RecreateUnchanged:
		if known {
			u.changeMemory(func(m *updateMemory) { delete(m.Failed, res.Name) })
		}
	}
}

// Batch returns a copy of the running or last batch, or nil.
func (u *ContainerUpdater) Batch() *UpdateBatch {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.batch.copy()
}

// StartBatch updates several containers in the background, one at a time.
// skipped is only kept for the record.
func (u *ContainerUpdater) StartBatch(ctx context.Context, names []string, scheduled bool, skipped ...BatchItem) error {
	if err := u.findSelf(ctx); err != nil {
		return err
	}
	b := &UpdateBatch{Scheduled: scheduled, StartedAt: time.Now().UTC(), Skipped: skipped}
	for _, n := range u.updateOrder(ctx, names) {
		b.Items = append(b.Items, BatchItem{Name: n, State: itemWaiting})
	}
	u.mu.Lock()
	if u.batch != nil && u.batch.FinishedAt == nil {
		u.mu.Unlock()
		return errors.New("Constat is already updating several containers")
	}
	u.batch = b
	u.mu.Unlock()
	safeGo("container-updates", func() {
		self := u.runBatch(ctx, b, scheduled)
		u.endBatch()
		if self == "" {
			return
		}
		// Last, because Constat stops while its container is replaced.
		if err := u.claimForBatch(ctx, self); err != nil {
			log.Printf("Update: %s (Constat itself) not started: %v", self, err)
			return
		}
		defer u.release()
		u.startSelf(ctx, self, scheduled)
	})
	return nil
}

// updateOrder puts containers that others share a network with last, so a
// network that goes away does so once, after everything else is in place.
func (u *ContainerUpdater) updateOrder(ctx context.Context, names []string) []string {
	names = slices.Clone(names)
	sort.Strings(names)
	names = slices.Compact(names)
	sharers := make(map[string]int)
	for _, n := range names {
		if info, err := u.docker.ContainerInspect(ctx, n); err == nil {
			if deps, err := u.allDependents(ctx, info.ID, map[string]string{}); err == nil {
				sharers[n] = len(deps)
			}
		}
	}
	sort.SliceStable(names, func(i, j int) bool { return sharers[names[i]] < sharers[names[j]] })
	// Constat itself goes last: it stops while its container is replaced.
	if self := u.selfName(ctx); self != "" {
		if i := slices.Index(names, self); i >= 0 {
			names = append(slices.Delete(names, i, i+1), self)
		}
	}
	return names
}

// runBatch updates the containers one by one. Constat's own container is
// left for the caller; its name is returned.
func (u *ContainerUpdater) runBatch(ctx context.Context, b *UpdateBatch, scheduled bool) (self string) {
	var results []RecreateResult
	me := u.selfName(ctx)
	for i := range b.Items {
		name := b.Items[i].Name
		if u.batchStopping() {
			u.setItem(i, itemSkipped, "")
			continue
		}
		if name == me {
			self = name
			u.setItem(i, itemSelf, "Constat updates itself last and restarts. Its result comes in a message of its own.")
			continue
		}
		if err := u.claimForBatch(ctx, name); err != nil {
			u.setItem(i, itemSkipped, "")
			if !u.batchStopping() {
				res := refused(name, err)
				u.setItem(i, string(res.Outcome), err.Error())
				results = append(results, res)
			}
			continue
		}
		u.setItem(i, itemUpdating, "")
		res := func() RecreateResult {
			defer u.release()
			return u.update(ctx, name)
		}()
		note := res.Error
		if note == "" {
			_, note, _ = strings.Cut(resultText(res, ""), "\n")
		}
		u.setItem(i, string(res.Outcome), strings.ReplaceAll(note, "**", ""))
		if res.Outcome != RecreateUnchanged && res.Outcome != RecreateRefused {
			u.addEvent(res)
		}
		results = append(results, res)
	}
	if title, text, ok := batchMessage(results, scheduled); title != "" {
		notifyUpdate(title, text, ok)
	}
	return self
}

func (u *ContainerUpdater) endBatch() {
	u.mu.Lock()
	now := time.Now().UTC()
	u.batch.FinishedAt = &now
	last := u.batch.copy()
	u.mu.Unlock()
	if last.Scheduled {
		u.changeMemory(func(m *updateMemory) { m.Last = last })
	}
}

// claimForBatch claims the updater as soon as it is free.
func (u *ContainerUpdater) claimForBatch(ctx context.Context, name string) error {
	for deadline := time.Now().Add(batchWait); ; {
		err := u.claim(name, StepPull)
		if err == nil {
			u.mu.Lock()
			u.job.Batch = true
			u.mu.Unlock()
			return nil
		}
		if u.batchStopping() || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (u *ContainerUpdater) setItem(i int, state, note string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.batch.Items[i].State, u.batch.Items[i].Note = state, note
}

// StopBatch leaves the containers that have not been started on alone.
func (u *ContainerUpdater) StopBatch() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.batch != nil && u.batch.FinishedAt == nil {
		u.batch.Stopping = true
	}
}

func (u *ContainerUpdater) batchStopping() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.batch.Stopping
}

// resultText is updateMessage's text.
func resultText(res RecreateResult, image string) string {
	_, text, _ := updateMessage(res, image)
	return text
}

// batchMessage sums up a batch in one notification. An empty title means
// there is nothing to tell.
func batchMessage(results []RecreateResult, scheduled bool) (title, text string, ok bool) {
	var updated, problems []string
	ok = true
	told := scheduled
	for _, res := range results {
		image := res.Image
		if image == "" {
			image = res.Name
		}
		switch res.Outcome {
		case RecreateUnchanged:
			continue
		case RecreateRefused:
			problems = append(problems, fmt.Sprintf("**%s** was not updated: %s", res.Name, res.Error))
			ok = false
			continue
		}
		told = true
		_, t, fine := updateMessage(res, image)
		if res.Outcome == RecreateDone {
			line := updatedLine(res.Name, image)
			if res.Stopped {
				line += " (still stopped)"
			}
			updated = append(updated, line)
			if _, rest, more := strings.Cut(t, "\n"); more && (!fine || res.Warning != "") {
				problems = append(problems, fmt.Sprintf("**%s** is updated, but:\n%s", res.Name, rest))
			}
		} else {
			if scheduled && res.Digest != "" {
				t += "\nAutomatic updates leave it alone until there is a newer version."
			}
			problems = append(problems, t)
		}
		ok = ok && fine
	}
	if !told || len(updated)+len(problems) == 0 {
		return "", "", true
	}
	title = "Containers Updated"
	if scheduled {
		title = "Automatic Updates"
	}
	var parts []string
	if len(updated) > 0 {
		what := "containers"
		if len(updated) == 1 {
			what = "container"
		}
		parts = append(parts, fmt.Sprintf("%d %s updated:\n%s", len(updated), what, strings.Join(updated, "\n")))
	}
	if !ok {
		title += " With Problems"
	}
	return title, strings.Join(append(parts, problems...), "\n\n"), ok
}

// ---- HTTP ----

// handlePreviewUpdates lists the outdated containers and what updating each
// of them means.
func (app *App) handlePreviewUpdates(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	out := []UpdatePreview{}
	for _, name := range app.outdated() {
		p, err := app.updater.Preview(ctx, name)
		if err != nil {
			log.Printf("Update: preview %s: %v", name, err)
			continue // gone since the check
		}
		out = append(out, p)
	}
	writeJSON(w, map[string]any{"containers": out})
}

// outdated returns the names of the containers with a newer image, without
// the ones that are left out of update checks.
func (app *App) outdated() []string {
	var skip []string
	if cfg, err := ReadConfig(configPath); err == nil {
		skip = nameList(strings.ToLower(cfg.UpdateExclude))
	}
	var out []string
	for name, s := range app.updateChecker.GetResults() {
		if s.HasUpdate && !slices.Contains(skip, strings.ToLower(name)) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func nameList(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func (app *App) handleStartUpdates(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Names []string `json:"names"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, 400, "Invalid request")
		return
	}
	if len(req.Names) == 0 || slices.ContainsFunc(req.Names, func(n string) bool { return !validContainerName.MatchString(n) }) {
		writeError(w, 400, "Choose at least one container")
		return
	}
	// The updates outlive the request.
	if err := app.updater.StartBatch(context.WithoutCancel(r.Context()), req.Names, false); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, map[string]string{"status": "started"})
}

func (app *App) handleStopUpdates(w http.ResponseWriter, r *http.Request) {
	app.updater.StopBatch()
	writeJSON(w, map[string]string{"status": "stopping"})
}
