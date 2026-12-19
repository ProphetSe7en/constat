package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

var weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"} // as time.Weekday

func validateAutoUpdate(c *ConfigData) error {
	for _, v := range []string{c.UnraidStatus, c.AutoUpdateEnabled, c.RemoveOldImage} {
		if v != "" && v != "true" && v != "false" {
			return errors.New("unraidStatus, autoUpdateEnabled and removeOldImage must be 'true' or 'false'")
		}
	}
	if c.AutoUpdateTime != "" {
		if _, err := parseCleanupTime(c.AutoUpdateTime); err != nil {
			return errors.New("Automatic updates: the time must look like 04:00 or 04:00 AM")
		}
	}
	for _, d := range nameList(c.AutoUpdateDays) {
		if !slices.Contains(weekdays, d) {
			return errors.New("Automatic updates: days are written as mon, tue, wed, thu, fri, sat and sun")
		}
	}
	if c.AutoUpdateMode != "" && c.AutoUpdateMode != "only" && c.AutoUpdateMode != "except" {
		return errors.New("autoUpdateMode must be 'only' or 'except'")
	}
	for _, n := range append(nameList(c.AutoUpdateOnly), nameList(c.AutoUpdateExcept)...) {
		if !validContainerName.MatchString(n) {
			return errors.New("Automatic updates: " + n + " is not a container name")
		}
	}
	return nil
}

// autoUpdateDue reports whether automatic updates should run at now. key is
// the same for the whole minute, and tells two runs apart.
func autoUpdateDue(c *ConfigData, now time.Time) (key string, due bool) {
	if c.UpdateCheckEnabled != "true" || c.AutoUpdateEnabled != "true" {
		return "", false
	}
	at, err := parseCleanupTime(c.AutoUpdateTime)
	if err != nil {
		return "", false
	}
	if loc, err := time.LoadLocation(c.Timezone); err == nil && c.Timezone != "" {
		now = now.In(loc)
	}
	days := nameList(c.AutoUpdateDays)
	if len(days) > 0 && !slices.Contains(days, weekdays[now.Weekday()]) {
		return "", false
	}
	return now.Format("2006-01-02 15:04"), now.Hour() == at[0] && now.Minute() == at[1]
}

// autoUpdateWants reports whether the schedule may update a container.
// Constat itself only when that is ticked, whatever the mode.
func autoUpdateWants(c *ConfigData, name string, self ...string) bool {
	if len(self) > 0 && self[0] != "" && name == self[0] {
		return c.AutoUpdateSelf == "true"
	}
	if c.AutoUpdateMode == "except" {
		return !slices.Contains(nameList(c.AutoUpdateExcept), name)
	}
	return slices.Contains(nameList(c.AutoUpdateOnly), name)
}

// RunSchedule updates containers at the times set in the settings.
func (u *ContainerUpdater) RunSchedule(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second) // never skips a minute
	defer ticker.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cfg, err := ReadConfig(configPath)
		if err != nil {
			log.Printf("AutoUpdate: failed to read config: %v", err)
			continue
		}
		if key, due := autoUpdateDue(cfg, time.Now()); due && key != last {
			last = key
			u.runSchedule(ctx, cfg)
		}
	}
}

func (u *ContainerUpdater) runSchedule(ctx context.Context, cfg *ConfigData) {
	log.Println("AutoUpdate: started")
	uc := u.app.updateChecker
	fresh := uc.CheckNow(ctx)
	results := uc.GetResults()
	var names []string
	var skipped []BatchItem
	me := u.selfName(ctx)
	skip := func(name, why string) {
		log.Printf("AutoUpdate: %s skipped: %s", name, why)
		skipped = append(skipped, BatchItem{Name: name, State: itemSkipped, Note: why})
	}
	for _, name := range u.app.outdated() {
		if !autoUpdateWants(cfg, name, me) {
			continue
		}
		u.mu.Lock()
		bad := u.memory.Failed[name]
		u.mu.Unlock()
		if bad != "" && bad == results[name].RemoteDigest {
			skip(name, "this version did not work last time")
			continue
		}
		p, err := u.Preview(ctx, name)
		switch {
		case err != nil:
			skip(name, err.Error())
		case p.Problem != "":
			skip(name, p.Problem)
		case !p.Running:
			skip(name, "it is stopped")
		default:
			names = append(names, name)
		}
	}
	// The ones updated now are told about when that is done.
	uc.notifyNew(slices.DeleteFunc(fresh, func(n string) bool { return slices.Contains(names, n) }))
	if err := u.StartBatch(context.WithoutCancel(ctx), names, true, skipped...); err != nil {
		log.Printf("AutoUpdate: not started: %v", err)
	}
}

// handleAutoUpdateInfo tells the settings page what it needs to know.
func (app *App) handleAutoUpdateInfo(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	u := app.updater
	_ = u.findSelf(ctx)
	u.mu.Lock()
	self, last := u.rec.selfID, u.memory.Last.copy()
	failed := []string{}
	for n := range u.memory.Failed {
		failed = append(failed, n)
	}
	u.mu.Unlock()
	if self != "" {
		if info, err := u.docker.ContainerInspect(ctx, self); err == nil {
			self = strings.TrimPrefix(info.Name, "/")
		}
	}
	sort.Strings(failed)
	writeJSON(w, map[string]any{"unraid": app.unraid, "self": self, "last": last, "failed": failed})
}
