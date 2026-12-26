package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

const (
	updateJournalPath = "/config/container-update.json"
	// quietPath tells constat.sh which containers are being replaced.
	quietPath = "/tmp/constat-quiet.tsv"
	// quietGrace is how long after an update late Docker events may arrive.
	quietGrace = 10 * time.Second
	// sequenceWait is how long an update waits for a running sequence.
	sequenceWait = 15 * time.Minute
)

// Steps of an update besides the ones the Recreator reports.
const (
	stepWaiting    RecreateStep = "waiting"
	stepRecovering RecreateStep = "recovering"
	stepDone       RecreateStep = "done"
	stepRepairing  RecreateStep = "repairing"
)

// repairWait is how long a network repair waits for an update to finish.
const repairWait = 30 * time.Minute

// UpdateJob is the update that is running, or the last one that ran.
type UpdateJob struct {
	Name string `json:"name"`
	// Batch is true when it is one of several that were asked for at once.
	Batch bool `json:"batch,omitempty"`
	// Repair is true when the parent watch is giving the containers that
	// use Name's network their network back. Name itself is not touched.
	Repair bool `json:"repair,omitempty"`
	// Container is the one being worked on: Name itself, or one that
	// shares its network.
	Container  string          `json:"container"`
	Step       RecreateStep    `json:"step"`
	StartedAt  time.Time       `json:"startedAt"`
	FinishedAt *time.Time      `json:"finishedAt,omitempty"`
	Result     *RecreateResult `json:"result,omitempty"`
}

// ContainerUpdater runs container updates, one at a time, and keeps the rest
// of Constat out of the way while it does: auto-restart, sequences, image
// cleanup and state notifications.
type ContainerUpdater struct {
	app    *App
	docker *client.Client
	rec    *Recreator
	quiet  *quietList

	mu     sync.Mutex
	active bool
	job    *UpdateJob
	held   bool // sequences are on hold
	batch  *UpdateBatch
	memory updateMemory

	unraidMu sync.Mutex // one helper for Unraid's files at a time
}

func NewContainerUpdater(app *App, docker *client.Client) *ContainerUpdater {
	u := &ContainerUpdater{app: app, docker: docker, rec: NewRecreator(docker), quiet: newQuietList(quietPath)}
	u.rec.journalPath = updateJournalPath
	u.memory = loadUpdateMemory(updateMemoryPath)
	u.rec.guard = guardDockerHost(docker.DaemonHost())
	u.rec.registryAuth = func(ref string) string {
		if app.registryStore == nil {
			return ""
		}
		return BuildRegistryAuthFrom(app.registryStore.Snapshot(), ref)
	}
	u.rec.suppress = func(name string, d time.Duration) {
		app.restartManager.Suppress(name, d)
		u.quiet.mute(name, d)
	}
	u.rec.begin = u.holdSequences
	u.rec.progress = u.setStep
	u.rec.logs = func(id string) string { return app.fetchLastLogLines(id, 15) }
	return u
}

// Recover finishes or undoes an update that was cut off when Constat or the
// server stopped. Call it once, before anything else acts on containers.
func (u *ContainerUpdater) Recover(ctx context.Context) {
	if !u.startRecovery() {
		return
	}
	safeGo("update-recover", func() {
		// Right after a boot the network or a device may not be ready yet.
		for try := 1; ; try++ {
			if u.recoverOnce(ctx, try == recoverTries) || try == recoverTries {
				return
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(recoverPause):
				}
				if names, err := u.rec.Interrupted(); err == nil && len(names) == 0 {
					return // an update of the same container got there first
				}
				if u.startRecovery() {
					break
				}
			}
		}
	})
}

const (
	recoverTries = 10
	recoverPause = time.Minute
)

// startRecovery claims the updater if there is something to recover.
func (u *ContainerUpdater) startRecovery() bool {
	names, err := u.rec.Interrupted()
	if err == nil && len(names) == 0 {
		return false
	}
	main := ""
	if len(names) > 0 {
		main = names[0]
	}
	if u.claim(main, stepRecovering) != nil {
		return false
	}
	if !u.app.sequences.TryHold() {
		u.release()
		return false
	}
	u.mu.Lock()
	u.held = true
	u.mu.Unlock()
	for _, n := range names {
		u.rec.suppress(n, maxHealthWait)
	}
	return true
}

// recoverOnce makes one attempt and reports whether everything is in order.
// Failures are only told about after the last one.
func (u *ContainerUpdater) recoverOnce(ctx context.Context, last bool) bool {
	defer u.release()
	if err := u.findSelf(ctx); err != nil {
		log.Printf("Update: %v", err)
		return false
	}
	ok := true
	for _, res := range u.rec.Recover(ctx) {
		failed := res.Outcome == RecreateFailed
		ok = ok && !failed
		u.mu.Lock()
		if u.job.Name == "" || u.job.Name == res.Name {
			u.job.Name, u.job.Result = res.Name, &res
		}
		u.mu.Unlock()
		if !failed || last {
			title, text := recoveredMessage(res)
			u.tell(res, title, text, !failed)
		}
	}
	return ok
}

// findSelf works out which container Constat runs in, by leaving a file and
// asking Docker which container has it. Everything simpler can be wrong: the
// hostname can be set to anything, and with a shared network the mounts
// belong to the other container.
func (u *ContainerUpdater) findSelf(ctx context.Context) error {
	u.mu.Lock()
	known := u.rec.selfID != ""
	u.mu.Unlock()
	if _, err := os.Stat("/.dockerenv"); known || err != nil {
		return nil // not in a container, so it cannot replace itself either
	}
	f, err := os.CreateTemp("", "constat-self-")
	if err != nil {
		return fmt.Errorf("cannot find out which container Constat runs in: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	var ids []string
	if id := mountedContainerID(); id != "" {
		ids = append(ids, id)
	}
	list, err := u.docker.ContainerList(ctx, container.ListOptions{})
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	for _, id := range ids {
		if _, serr := u.docker.ContainerStatPath(ctx, id, f.Name()); serr == nil {
			u.mu.Lock()
			u.rec.selfID = id
			u.mu.Unlock()
			return nil
		}
	}
	return errors.Join(errors.New("Constat could not find out which container it runs in itself, so it cannot update containers safely"), err)
}

// guardDockerHost refuses the container that Constat reaches Docker through,
// when it uses a socket proxy instead of the socket. With that one stopped,
// nothing could be started again.
func guardDockerHost(daemon string) func(container.InspectResponse) error {
	addr, err := url.Parse(daemon)
	if err != nil || addr.Hostname() == "" || addr.Scheme == "unix" || addr.Scheme == "npipe" {
		return nil
	}
	host, port := addr.Hostname(), addr.Port()
	return func(info container.InspectResponse) error {
		names := []string{strings.TrimPrefix(info.Name, "/")}
		if info.Config != nil {
			names = append(names, info.Config.Hostname)
		}
		if info.NetworkSettings != nil {
			for _, n := range info.NetworkSettings.Networks {
				if n != nil {
					names = append(append(append(names, n.IPAddress, n.GlobalIPv6Address), n.Aliases...), n.DNSNames...)
				}
			}
		}
		is := slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, host) })
		if info.HostConfig != nil && port != "" {
			for _, bindings := range info.HostConfig.PortBindings {
				for _, b := range bindings {
					is = is || b.HostPort == port
				}
			}
			if info.HostConfig.NetworkMode.IsHost() && info.Config != nil {
				for p := range info.Config.ExposedPorts {
					is = is || p.Port() == port
				}
			}
		}
		if is {
			return errors.New("Constat reaches Docker through this container, so it cannot replace it")
		}
		return nil
	}
}

// Start updates a container in the background.
func (u *ContainerUpdater) Start(ctx context.Context, name string) error {
	if err := u.findSelf(ctx); err != nil {
		return err
	}
	if b := u.Batch(); b != nil && b.FinishedAt == nil {
		return errors.New("Constat is updating several containers. Try again when it is done")
	}
	if err := u.claim(name, StepPull); err != nil {
		return err
	}
	if u.isSelf(ctx, name) {
		safeGo("self-update", func() {
			defer u.release()
			u.startSelf(ctx, name, false)
		})
		return nil
	}
	safeGo("container-update", func() {
		defer u.release()
		u.report(u.update(ctx, name))
	})
	return nil
}

// update replaces the container that has been claimed, and notes the result
// everywhere except in the notifications.
func (u *ContainerUpdater) update(ctx context.Context, name string) RecreateResult {
	started := time.Now()
	req := RecreateRequest{Name: name, Pull: true, LeaveDependents: u.cnafLooksAfter(ctx, name)}
	res := u.rec.RecreateWithDependents(ctx, req)
	log.Printf("Update: %s: %s %s", name, res.Outcome, res.Error)
	if res.Outcome == RecreateDone && res.OldImageID != "" && res.OldImageID != res.NewImageID {
		if cfg, err := ReadConfig(configPath); err == nil && cfg.RemoveOldImage == "true" {
			u.removeOldImage(context.WithoutCancel(ctx), name, res.OldImageID)
		}
	}
	if res.Outcome == RecreateDone || res.Outcome == RecreateUnchanged {
		if u.app.updateChecker != nil {
			u.app.updateChecker.MarkUpdated(name, started)
		}
		if cfg, err := ReadConfig(configPath); err == nil && cfg.UnraidStatus == "true" {
			if err := u.tellUnraid(context.WithoutCancel(ctx), name, res.Image, res.Digest); err != nil {
				log.Printf("Update: %s: could not update Unraid's status: %v", name, err)
				res.Warning = strings.TrimPrefix(res.Warning+". Unraid's Docker page could not be told about the update: "+err.Error(), ". ")
			}
		}
	}
	u.remember(res)
	u.mu.Lock()
	u.job.Result = &res
	u.mu.Unlock()
	return res
}

func (u *ContainerUpdater) claim(name string, step RecreateStep) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.active && u.job.Repair {
		return fmt.Errorf("Constat is giving the containers that use the network of %s their network back. Try again in a moment", u.job.Name)
	}
	if u.active {
		return fmt.Errorf("%s is being updated. Try again when it is done", u.job.Name)
	}
	if !u.app.imageWork.TryLock() {
		return errors.New("image cleanup is running. Try again in a moment")
	}
	u.active = true
	u.job = &UpdateJob{Name: name, Container: name, Step: step, StartedAt: time.Now().UTC()}
	return nil
}

// runRepair runs a network repair for a parent's dependents as the one job
// on containers, as soon as no update runs, and holds sequences and auto
// restart off the containers it touches the same way.
func (u *ContainerUpdater) runRepair(ctx context.Context, parent string, waiting func(), fn func(ctx context.Context)) error {
	told := false
	for deadline := time.Now().Add(repairWait); ; {
		err := u.claim(parent, stepRepairing)
		if err == nil {
			break
		}
		if !told && waiting != nil {
			waiting()
			told = true
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	u.mu.Lock()
	u.job.Repair = true
	u.mu.Unlock()
	defer u.release()
	fn(ctx)
	return nil
}

// repairing reports whether the job that runs is a network repair.
func (u *ContainerUpdater) repairing() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.active && u.job != nil && u.job.Repair
}

func (u *ContainerUpdater) release() {
	// Everything that was replaced starts afresh: no old restart count and
	// no "stopped" badge from before.
	touched := u.quiet.settle(quietGrace)
	for _, n := range touched {
		u.app.restartManager.Reset(n)
		if u.app.stats != nil {
			u.app.stats.SetContainerStatus(n, "")
		}
	}
	u.mu.Lock()
	held := u.held
	u.held, u.active = false, false
	now := time.Now().UTC()
	u.job.FinishedAt, u.job.Step = &now, stepDone
	u.mu.Unlock()
	u.app.imageWork.Unlock()
	if held {
		u.app.sequences.ReleaseHold()
	}
	u.catchUp(touched)
	if len(touched) > 0 && u.app.stats != nil {
		u.app.stats.Resync()
		// Starts right after the swap may still be under way.
		time.AfterFunc(3*time.Second, u.app.stats.Resync)
	}
}

// catchUp hands containers that turned unhealthy during the update to
// auto-restart. Docker tells about it once, and that was left out.
func (u *ContainerUpdater) catchUp(names []string) {
	for _, n := range names {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		info, err := u.docker.ContainerInspect(ctx, n)
		cancel()
		if err != nil || info.State == nil || info.State.Health == nil || info.Config == nil || info.State.Health.Status != container.Unhealthy {
			continue
		}
		auto := u.app.autoRestartEligible(n, info.Config.Labels)
		u.app.events.Add(Event{Timestamp: time.Now(), Container: n, Image: info.Config.Image, Type: "health", Action: "unhealthy", AutoRestart: auto})
		if auto {
			u.app.restartManager.OnUnhealthy(n, info.ID)
		}
	}
}

// holdSequences makes new sequence runs wait in the queue, after waiting for
// one that is running. Called once per container; the hold lasts until the
// whole update is done.
func (u *ContainerUpdater) holdSequences(ctx context.Context) error {
	u.mu.Lock()
	held := u.held
	step := u.job.Step
	u.mu.Unlock()
	if held {
		return nil
	}
	deadline := time.Now().Add(sequenceWait)
	for !u.app.sequences.TryHold() {
		u.setStep("", stepWaiting)
		if time.Now().After(deadline) {
			return errors.New("a sequence was running the whole time. Try again when it is done")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	u.mu.Lock()
	u.held = true
	u.mu.Unlock()
	u.setStep("", step)
	return nil
}

func (u *ContainerUpdater) setStep(name string, s RecreateStep) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.job == nil {
		return
	}
	if name != "" {
		u.job.Container = name
	}
	u.job.Step = s
}

// Job returns a copy of the running or last update, or nil.
func (u *ContainerUpdater) Job() *UpdateJob {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.job == nil {
		return nil
	}
	j := *u.job
	return &j
}

// SelfID is the container Constat runs in, looked up the first time, or ""
// when Constat does not run in a container.
func (u *ContainerUpdater) SelfID(ctx context.Context) string {
	_ = u.findSelf(ctx)
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.rec.selfID
}

// Works reports whether a container is part of the update that is running.
func (u *ContainerUpdater) Works(name string) bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	active, main := u.active, ""
	if active {
		main = u.job.Name
	}
	u.mu.Unlock()
	name = realName(name)
	return active && (name == main || u.quiet.muted(name))
}

// ignoresEvent reports whether a Docker event is only a step of an update.
func (u *ContainerUpdater) ignoresEvent(name, action string) bool {
	if u == nil {
		return false
	}
	if isSwapName(name) {
		return true
	}
	if !u.quiet.muted(name) {
		return false
	}
	// Afterwards only late start and stop events are left out. A container
	// that turns unhealthy then really is.
	return u.Works(name) || !strings.HasPrefix(action, "health_status")
}

// ---- preview ----

// UpdatePreview is what the confirmation shows.
type UpdatePreview struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	Running bool   `json:"running"`
	// Dependents share the container's network and go down with it.
	Dependents []string `json:"dependents"`
	// CNAF is true when CNAF reconnects them instead of Constat.
	CNAF bool `json:"cnaf"`
	// Problem says why the container cannot be updated, or "".
	Problem string `json:"problem,omitempty"`
	// Self: it is Constat's own container, updated by a helper container.
	Self bool `json:"self,omitempty"`
}

func (u *ContainerUpdater) Preview(ctx context.Context, name string) (UpdatePreview, error) {
	p := UpdatePreview{Name: name, Dependents: []string{}}
	info, err := u.docker.ContainerInspect(ctx, name)
	if err != nil {
		return p, err
	}
	p.Image = info.Config.Image
	p.Running = info.State.Running
	ids, err := u.allDependents(ctx, info.ID, map[string]string{})
	if err != nil {
		return p, err
	}
	for _, n := range ids {
		p.Dependents = append(p.Dependents, n)
	}
	sort.Strings(p.Dependents)
	p.CNAF = len(ids) > 0 && u.cnafLooksAfter(ctx, name)
	if u.isSelf(ctx, name) {
		p.Self = true
		if err := u.selfProblem(ctx, info); err != nil {
			p.Problem = err.Error()
		}
		return p, nil
	}
	err = u.findSelf(ctx)
	if err == nil {
		_, _, err = u.rec.inspectAll(ctx, RecreateRequest{Name: name, Pull: true, LeaveDependents: p.CNAF}, true)
	}
	if err == nil {
		err = checkPullable(info.Config.Image, info.Image)
	}
	if err != nil {
		p.Problem = err.Error()
	}
	return p, nil
}

// allDependents follows shared networks all the way down.
func (u *ContainerUpdater) allDependents(ctx context.Context, id string, seen map[string]string) (map[string]string, error) {
	deps, err := u.rec.dependents(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, d := range deps {
		if _, ok := seen[d.id]; ok {
			continue
		}
		seen[d.id] = d.name
		if _, err := u.allDependents(ctx, d.id, seen); err != nil {
			return nil, err
		}
	}
	return seen, nil
}

// cnafLooksAfter reports whether ContainerNetwork AutoFix is running and set
// to reconnect the containers that share this one's network. Two tools
// recreating the same containers would get in each other's way.
func (u *ContainerUpdater) cnafLooksAfter(ctx context.Context, name string) bool {
	list, err := u.docker.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return false
	}
	for _, c := range list {
		if !isCNAFImage(c.Image) {
			continue
		}
		info, err := u.docker.ContainerInspect(ctx, c.ID)
		if err != nil || info.Config == nil {
			continue
		}
		for _, m := range cnafMasters(info.Config.Env) {
			if m == name {
				return true
			}
		}
	}
	return false
}

func isCNAFImage(ref string) bool {
	repo := path.Base(strings.SplitN(ref, "@", 2)[0])
	repo, _, _ = strings.Cut(repo, ":")
	return repo == "containernetwork-autofix" || repo == "cnaf"
}

// cnafMasters reads CNAF's MASTER_CONTAINER setting, a list of names.
func cnafMasters(env []string) []string {
	value := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "MASTER_CONTAINER="); ok {
			value = v
		}
	}
	var out []string
	for _, m := range strings.Split(value, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return []string{"GluetunVPN"} // CNAF's own default
	}
	return out
}

// ---- telling people ----

// updateMessage is the notification for a finished update. ok is false when
// something needs a look. An empty title means there is nothing to tell:
// nothing was changed, and the page that asked for the update shows why.
func updateMessage(res RecreateResult, image string) (title, text string, ok bool) {
	var lines []string
	ok = true
	switch res.Outcome {
	case RecreateDone:
		title = "Container Updated"
		lines = append(lines, updatedLine(res.Name, image))
		if res.Stopped {
			lines = append(lines, "It is still stopped, so the new version has not been checked.")
		}
	case RecreateRolledBack:
		title, ok = "Update Failed", false
		lines = append(lines, fmt.Sprintf("**%s** could not be updated. The previous version is back.", res.Name), "Reason: "+res.Error)
	case RecreateFailed:
		title, ok = "Update Failed", false
		lines = append(lines, fmt.Sprintf("**%s** could not be updated and needs a look.", res.Name), "Reason: "+res.Error)
	default:
		return "", "", true
	}
	if res.Warning != "" {
		lines = append(lines, "Note: "+res.Warning)
	}
	var moved []string
	var walk func(deps []RecreateResult)
	walk = func(deps []RecreateResult) {
		for _, d := range deps {
			switch {
			case d.Outcome == RecreateDone && d.Warning != "":
				lines = append(lines, fmt.Sprintf("**%s** was reconnected, but: %s", d.Name, d.Warning))
				ok = false
			case d.Error != "":
				lines = append(lines, fmt.Sprintf("**%s** could not be reconnected: %s", d.Name, d.Error))
				ok = false
			default:
				moved = append(moved, d.Name)
			}
			walk(d.Dependents)
		}
	}
	walk(res.Dependents)
	if len(moved) > 0 {
		lines = append(lines, "Reconnected to its network: "+strings.Join(moved, ", "))
	}
	return title, strings.Join(lines, "\n"), ok
}

// removeOldImage deletes the image an updated container used before. It is
// left alone when another container still uses it or it has the label
// constat.keep=true; the image cleanup decides about it then.
func (u *ContainerUpdater) removeOldImage(ctx context.Context, name, id string) {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	info, err := u.docker.ImageInspect(ctx, id)
	if err != nil {
		return // already gone
	}
	if info.Config != nil && info.Config.Labels["constat.keep"] == "true" {
		return
	}
	if _, err := u.docker.ImageRemove(ctx, id, image.RemoveOptions{PruneChildren: true}); err != nil {
		log.Printf("Update: %s: the old image is kept: %v", name, err)
		return
	}
	log.Printf("Update: %s: removed the old image %s", name, shortID(strings.TrimPrefix(id, "sha256:")))
}

// updatedLine lists an updated container the same way the message about
// available updates lists them.
func updatedLine(name, image string) string {
	return fmt.Sprintf("• **%s** — `%s`", name, image)
}

// recoveredMessage tells how an update that was cut off ended.
func recoveredMessage(res RecreateResult) (title, text string) {
	text = fmt.Sprintf("Constat was stopped while it updated **%s**. ", res.Name)
	switch res.Outcome {
	case RecreateDone:
		return "Interrupted Update", text + "The update was completed afterwards."
	case RecreateRolledBack:
		return "Interrupted Update", text + "The previous version is back."
	}
	return "Update Needs a Look", text + "It could not be cleaned up afterwards.\nReason: " + res.Error
}

func (u *ContainerUpdater) imageOf(name string) string {
	if info, err := u.docker.ContainerInspect(context.Background(), name); err == nil && info.Config != nil {
		return info.Config.Image
	}
	return name
}

func (u *ContainerUpdater) report(res RecreateResult) {
	if title, text, ok := updateMessage(res, u.imageOf(res.Name)); title != "" {
		u.tell(res, title, text, ok)
	}
}

// tell puts a result in the event feed and sends the notifications.
func (u *ContainerUpdater) tell(res RecreateResult, title, text string, ok bool) {
	u.addEvent(res)
	notifyUpdate(title, text, ok)
}

func (u *ContainerUpdater) addEvent(res RecreateResult) {
	image := u.imageOf(res.Name)
	e := Event{Timestamp: time.Now(), Container: res.Name, Image: image, Type: "update", Action: "updated", Detail: image}
	if res.Outcome != RecreateDone {
		e.Action, e.Detail = "update-failed", res.Error
	}
	u.app.events.Add(e)
}

func notifyUpdate(title, text string, ok bool) {
	color, priority := 0x57f287, 3
	if !ok {
		color, priority = 0xed4245, 8
	}
	safeGo("update-discord", func() { sendDiscordMaintenance(title, truncate(text, 3500), color) })
	safeGo("update-gotify", func() {
		bot := "Constat"
		if cfg, err := ReadConfig(configPath); err == nil && cfg.BotName != "" {
			bot = cfg.BotName
		}
		sendGotifyMessage(bot+": "+title, strings.ReplaceAll(text, "\n", "\n\n"), priority)
	})
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ---- names ----

// isSwapName reports whether a name is one Constat gives a container that
// only exists while an update lasts.
func isSwapName(name string) bool {
	return realName(name) != name || name == unraidHelper || name == unraidDisksHelper || isSelfHelper(name)
}

func realName(name string) string {
	return strings.TrimSuffix(strings.TrimSuffix(name, backupSuffix), failedSuffix)
}

// quietList holds the containers whose stops and starts are not news right
// now. It is also written to a file, for constat.sh.
type quietList struct {
	mu    sync.Mutex
	until map[string]time.Time
	late  bool // the update is over, only stragglers are left out
	path  string
}

func newQuietList(path string) *quietList {
	q := &quietList{until: make(map[string]time.Time), path: path}
	q.write() // clears what an earlier run left
	return q
}

func (q *quietList) mute(name string, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.late = false
	if t := time.Now().Add(d); t.After(q.until[name]) {
		q.until[name] = t
	}
	q.write()
}

func (q *quietList) muted(name string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return time.Now().Before(q.until[name])
}

// settle ends every entry after the grace time and returns their names.
func (q *quietList) settle(grace time.Duration) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	var names []string
	for n, t := range q.until {
		if t.Before(now) {
			delete(q.until, n)
			continue
		}
		q.until[n] = now.Add(grace)
		names = append(names, n)
	}
	q.late = true
	q.write()
	return names
}

func (q *quietList) write() {
	var b strings.Builder
	for n, t := range q.until {
		state := "active"
		if q.late {
			state = "late"
		}
		fmt.Fprintf(&b, "%s\t%d\t%s\n", n, t.Unix(), state)
	}
	if err := atomicWriteFile(q.path, []byte(b.String()), 0644); err != nil {
		log.Printf("Update: write %s: %v", q.path, err)
	}
}

// ---- HTTP ----

// containerName resolves the ID in a request path.
func (app *App) containerName(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !validContainerID.MatchString(id) {
		writeError(w, 400, "Invalid container ID")
		return "", false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	info, err := app.docker.ContainerInspect(ctx, id)
	if err != nil {
		writeError(w, 404, "Container not found. It may have been replaced, so refresh the page")
		return "", false
	}
	return strings.TrimPrefix(info.Name, "/"), true
}

func (app *App) handlePreviewContainerUpdate(w http.ResponseWriter, r *http.Request) {
	name, ok := app.containerName(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	p, err := app.updater.Preview(ctx, name)
	if err != nil {
		log.Printf("Update: preview %s: %v", name, err)
		writeError(w, 500, "Could not read the container")
		return
	}
	writeJSON(w, p)
}

func (app *App) handleStartContainerUpdate(w http.ResponseWriter, r *http.Request) {
	name, ok := app.containerName(w, r)
	if !ok {
		return
	}
	// The update outlives the request.
	if err := app.updater.Start(context.WithoutCancel(r.Context()), name); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, map[string]string{"status": "started"})
}

func (app *App) handleContainerUpdateStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"job": app.updater.Job(), "batch": app.updater.Batch()})
}

// notWhileUpdating refuses start, stop and the like for a container that is
// being replaced.
func (app *App) notWhileUpdating(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if j := app.updater.Job(); j != nil && j.FinishedAt == nil {
			name, ok := app.containerName(w, r)
			if !ok {
				return
			}
			if app.updater.Works(name) {
				writeError(w, 409, realName(name)+" is being updated. Try again when it is done")
				return
			}
		}
		next(w, r)
	}
}
