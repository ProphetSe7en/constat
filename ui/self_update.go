package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// Constat cannot replace its own container: it would stop itself halfway.
// So it downloads the new image, then starts a short-lived helper container
// from its current image that does the swap with the same engine as any
// other update, and stops once the new Constat works or the old one is back.
// Whichever Constat runs afterwards reads the helper's result and reports it.
const (
	// selfPlanPath says what the helper is to do.
	selfPlanPath = "/config/self-update.json"
	// selfJournalPath is the helper's own journal, kept apart from the one
	// the running Constat recovers at startup.
	selfJournalPath = "/config/self-update-journal.json"
	// selfResultPath is where the helper leaves what came of it.
	selfResultPath = "/config/self-update-result.json"
	// selfHelperSuffix is added to Constat's container name for the helper.
	selfHelperSuffix = "-constat-updater"
	// selfHelperArg makes the program do the helper's work and stop.
	selfHelperArg = "update-constat"
	// selfHelperLabel marks the helper container.
	selfHelperLabel = "constat.helper"
	// selfVerifyWait is how long a helper may take in all.
	selfVerifyWait = maxHealthWait + 10*time.Minute
)

// selfPlan is written by Constat before it starts the helper.
type selfPlan struct {
	Name     string    `json:"name"`
	Ref      string    `json:"ref"`
	Digest   string    `json:"digest,omitempty"`
	OldImage string    `json:"oldImage"` // what the image name pointed at before the download
	Started  time.Time `json:"started"`
	// Scheduled: part of an automatic update run.
	Scheduled bool `json:"scheduled,omitempty"`
}

// selfResult is written by the helper when it is done.
type selfResult struct {
	Plan     selfPlan       `json:"plan"`
	Recover  bool           `json:"recover,omitempty"` // it finished a helper that was cut off
	Result   RecreateResult `json:"result"`
	Finished time.Time      `json:"finished"`
}

func selfHelperName(self string) string { return self + selfHelperSuffix }

// isSelfHelper reports whether a container name is a self-update helper.
func isSelfHelper(name string) bool { return strings.HasSuffix(name, selfHelperSuffix) }

// selfName returns the name of Constat's own container, or "".
func (u *ContainerUpdater) selfName(ctx context.Context) string {
	if err := u.findSelf(ctx); err != nil {
		return ""
	}
	u.mu.Lock()
	id := u.rec.selfID
	u.mu.Unlock()
	if id == "" {
		return ""
	}
	info, err := u.docker.ContainerInspect(ctx, id)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(info.Name, "/")
}

// isSelf reports whether name is Constat's own container.
func (u *ContainerUpdater) isSelf(ctx context.Context, name string) bool {
	self := u.selfName(ctx)
	return self != "" && self == name
}

// startSelf updates Constat itself. The updater is claimed; it stays
// claimed until the helper is done or this Constat is stopped by it.
func (u *ContainerUpdater) startSelf(ctx context.Context, name string, scheduled bool) {
	res, plan, started := u.launchSelf(ctx, name, scheduled)
	if !started {
		u.finishSelf(ctx, selfResult{Plan: plan, Result: res, Finished: time.Now().UTC()}, true)
		return
	}
	log.Printf("Update: %s: the helper is replacing Constat's container", name)
	// If the helper turns back before it stops this Constat, report here.
	u.awaitSelfHelper(ctx, name)
}

// launchSelf downloads the new image and starts the helper. started is
// false when nothing was handed to the helper; res says why.
func (u *ContainerUpdater) launchSelf(ctx context.Context, name string, scheduled bool) (res RecreateResult, plan selfPlan, started bool) {
	plan = selfPlan{Name: name, Started: time.Now().UTC(), Scheduled: scheduled}
	no := func(err error) (RecreateResult, selfPlan, bool) { return refused(name, err), plan, false }
	u.mu.Lock()
	selfID := u.rec.selfID
	u.mu.Unlock()
	me, err := u.docker.ContainerInspect(ctx, selfID)
	if err != nil {
		return no(err)
	}
	if err := u.selfProblem(ctx, me); err != nil {
		return no(err)
	}
	ref := me.Config.Image
	plan.Ref = ref
	plan.OldImage = u.rec.imageID(ctx, ref)
	res = RecreateResult{Name: name, OldID: me.ID, OldImageID: me.Image}

	u.setStep(name, StepPull)
	digest, err := u.rec.pull(ctx, ref)
	if err != nil {
		return no(fmt.Errorf("pull %s: %w", ref, err))
	}
	plan.Digest = digest
	res.Image, res.Digest = ref, digest
	newImage := u.rec.imageID(ctx, ref)
	res.NewImageID = newImage
	if newImage == "" || newImage == me.Image {
		res.Outcome = RecreateUnchanged
		return res, plan, false
	}
	putTagBack := func() {
		if plan.OldImage != "" {
			if err := u.docker.ImageTag(context.WithoutCancel(ctx), plan.OldImage, ref); err != nil {
				log.Printf("Update: %s: could not point %s back at the previous image: %v", name, ref, err)
			}
		}
	}
	if err := u.holdSequences(ctx); err != nil {
		putTagBack()
		return no(err)
	}
	raw, _ := json.MarshalIndent(plan, "", "  ")
	_ = os.Remove(selfResultPath)
	if err := durableWriteFile(selfPlanPath, raw, 0600); err != nil {
		putTagBack()
		return no(fmt.Errorf("cannot write %s: %w", selfPlanPath, err))
	}
	u.setStep(name, StepReplace)
	if err := u.runSelfHelper(ctx, me, false); err != nil {
		putTagBack()
		_ = os.Remove(selfPlanPath)
		return no(fmt.Errorf("cannot start the helper container: %w", err))
	}
	return res, plan, true
}

// selfProblem says why Constat cannot update itself, or nil.
func (u *ContainerUpdater) selfProblem(ctx context.Context, me container.InspectResponse) error {
	if me.Config == nil || me.HostConfig == nil || me.State == nil {
		return errors.New("docker returned an incomplete description of Constat's container")
	}
	if !configMounted(me) {
		return errors.New("Constat's /config folder is not kept outside the container, so the helper could not leave its result there")
	}
	if me.HostConfig.AutoRemove {
		return errors.New("Constat was started with --rm, so Docker would delete it when it stops and there would be no way back")
	}
	if me.Config.Labels["com.docker.swarm.task.id"] != "" {
		return errors.New("Constat is managed by Docker Swarm")
	}
	if err := checkPullable(me.Config.Image, me.Image); err != nil {
		return err
	}
	name := strings.TrimPrefix(me.Name, "/")
	for _, n := range []string{name + backupSuffix, name + failedSuffix} {
		if _, err := u.docker.ContainerInspect(ctx, n); err == nil {
			return fmt.Errorf("%s is left over from an earlier attempt. Check it and remove it first", n)
		}
	}
	if h, err := u.docker.ContainerInspect(ctx, selfHelperName(name)); err == nil && h.State != nil && h.State.Running {
		return errors.New("Constat is updating itself already")
	}
	return nil
}

func configMounted(me container.InspectResponse) bool {
	for _, m := range me.Mounts {
		if m.Destination == "/config" {
			return true
		}
	}
	return false
}

// runSelfHelper creates and starts the helper container. It runs Constat's
// current image, with Constat's own Docker access and /config.
func (u *ContainerUpdater) runSelfHelper(ctx context.Context, me container.InspectResponse, recovery bool) error {
	name := selfHelperName(strings.TrimPrefix(me.Name, "/"))
	gone := container.RemoveOptions{Force: true}
	if old, err := u.docker.ContainerInspect(ctx, name); err == nil {
		if old.State != nil && old.State.Running {
			return errors.New("the helper from an earlier attempt is still running")
		}
		_ = u.docker.ContainerRemove(ctx, name, gone)
	}
	cfg, host, nets := selfHelperSpec(me, u.docker.DaemonHost(), recovery)
	cctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	c, err := u.docker.ContainerCreate(cctx, cfg, host, nets, nil, name)
	if err != nil {
		return err
	}
	if err := u.docker.ContainerStart(cctx, c.ID, container.StartOptions{}); err != nil {
		_ = u.docker.ContainerRemove(context.WithoutCancel(ctx), c.ID, gone)
		return err
	}
	return nil
}

// selfHelperSpec describes the helper: Constat's image, environment and
// mounts, so it reaches Docker and /config the same way; no ports, no
// healthcheck, no restart. The network is only needed when Docker is
// reached over the network (a socket proxy).
func selfHelperSpec(me container.InspectResponse, daemon string, recovery bool) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	mode := "update"
	if recovery {
		mode = "recover"
	}
	cfg := &container.Config{
		Image:       me.Image,
		User:        me.Config.User,
		Env:         me.Config.Env,
		Entrypoint:  []string{"/constat-ui", selfHelperArg, mode},
		Labels:      map[string]string{selfHelperLabel: "self-update"},
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}
	host := &container.HostConfig{
		// Started again after a reboot of the host halfway; it then finishes
		// the job or puts the old Constat back. It exits 0 when it is done.
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 3},
		Binds:         me.HostConfig.Binds,
		Mounts:        me.HostConfig.Mounts,
		VolumesFrom:   me.HostConfig.VolumesFrom,
		GroupAdd:      me.HostConfig.GroupAdd,
		ExtraHosts:    me.HostConfig.ExtraHosts,
		DNS:           me.HostConfig.DNS,
		LogConfig:     me.HostConfig.LogConfig,
		SecurityOpt:   me.HostConfig.SecurityOpt,
		NetworkMode:   "none",
	}
	var nets *network.NetworkingConfig
	if addr, err := url.Parse(daemon); err == nil && addr.Scheme != "unix" && addr.Scheme != "npipe" {
		host.NetworkMode = me.HostConfig.NetworkMode
		if !host.NetworkMode.IsContainer() && !host.NetworkMode.IsHost() && me.NetworkSettings != nil {
			// The same networks, but no fixed address or MAC: the helper runs
			// next to Constat.
			nets = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
			for n := range me.NetworkSettings.Networks {
				nets.EndpointsConfig[n] = &network.EndpointSettings{}
			}
		}
	}
	return cfg, host, nets
}

// awaitSelfHelper waits for the helper to stop, then reports what it left.
// It is called by the Constat that started it and by the one that runs
// afterwards; the first to find the result reports it.
func (u *ContainerUpdater) awaitSelfHelper(ctx context.Context, self string) {
	name := selfHelperName(self)
	for {
		h, err := u.docker.ContainerInspect(ctx, name)
		if errdefs.IsNotFound(err) {
			break
		}
		if err != nil {
			log.Printf("Update: %s: %v", name, err)
			return
		}
		if h.State == nil || !h.State.Running {
			break
		}
		wctx, cancel := context.WithTimeout(ctx, selfVerifyWait)
		done, failed := u.docker.ContainerWait(wctx, h.ID, container.WaitConditionNotRunning)
		select {
		case <-done:
		case err := <-failed:
			if ctx.Err() == nil && wctx.Err() == nil {
				log.Printf("Update: waiting for %s: %v", name, err)
				time.Sleep(5 * time.Second)
			}
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
	}
	res, err := takeSelfResult()
	switch {
	case err == nil:
		u.finishSelf(ctx, res, false)
	case errors.Is(err, os.ErrNotExist):
		u.selfCutOff(ctx, self)
	default:
		log.Printf("Update: cannot read %s: %v", selfResultPath, err)
	}
	u.removeSelfHelper(ctx, name)
}

// selfCutOff deals with a helper that stopped without a result: the host
// went down or the helper was removed halfway. A recovery helper finishes
// the job, or puts the old Constat back.
func (u *ContainerUpdater) selfCutOff(ctx context.Context, self string) {
	if _, err := os.Stat(selfJournalPath); err != nil {
		_ = os.Remove(selfPlanPath) // never got to touch anything
		return
	}
	log.Printf("Update: the update of %s was cut off, starting a helper to finish it", self)
	u.mu.Lock()
	id := u.rec.selfID
	u.mu.Unlock()
	me, err := u.docker.ContainerInspect(ctx, id)
	if err == nil {
		u.removeSelfHelper(ctx, selfHelperName(self))
		err = u.runSelfHelper(ctx, me, true)
	}
	if err != nil {
		log.Printf("Update: could not start the helper: %v", err)
		var plan selfPlan
		readJSONFile(selfPlanPath, &plan)
		if plan.Name == "" {
			plan.Name = self
		}
		u.finishSelf(ctx, selfResult{Plan: plan, Recover: true, Finished: time.Now().UTC(), Result: RecreateResult{
			Name: self, Outcome: RecreateFailed,
			Error: "an update of Constat was cut off, and the helper that would finish it could not be started: " + err.Error(),
		}}, true)
		return
	}
	u.awaitSelfHelper(ctx, self)
}

func (u *ContainerUpdater) removeSelfHelper(ctx context.Context, name string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := u.docker.ContainerRemove(rctx, name, container.RemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
		log.Printf("Update: remove %s: %v", name, err)
	}
}

// takeSelfResult reads the helper's result once: the file is moved aside,
// so two Constats never both report it.
func takeSelfResult() (selfResult, error) {
	var res selfResult
	taken := selfResultPath + ".taken"
	if err := os.Rename(selfResultPath, taken); err != nil {
		return res, err
	}
	defer os.Remove(taken)
	err := readJSONFile(taken, &res)
	return res, err
}

func readJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed paths under /config
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// finishSelf does what follows an update, as for any other container, and
// reports it. local: this Constat ran the attempt itself and never handed
// it to a helper.
func (u *ContainerUpdater) finishSelf(ctx context.Context, sr selfResult, local bool) {
	res := sr.Result
	ctx = context.WithoutCancel(ctx)
	if !local {
		_ = os.Remove(selfPlanPath)
	}
	log.Printf("Update: %s (Constat itself): %s %s", res.Name, res.Outcome, res.Error)
	if res.Outcome == RecreateDone && res.OldImageID != "" && res.OldImageID != res.NewImageID {
		if cfg, err := ReadConfig(configPath); err == nil && cfg.RemoveOldImage == "true" {
			u.removeOldImage(ctx, res.Name, res.OldImageID)
		}
	}
	if res.Outcome == RecreateDone || res.Outcome == RecreateUnchanged {
		if u.app.updateChecker != nil {
			u.app.updateChecker.MarkUpdated(res.Name, time.Now())
		}
		if cfg, err := ReadConfig(configPath); err == nil && cfg.UnraidStatus == "true" && res.Digest != "" {
			if err := u.tellUnraid(ctx, res.Name, res.Image, res.Digest); err != nil {
				log.Printf("Update: %s: could not update Unraid's status: %v", res.Name, err)
				res.Warning = strings.TrimPrefix(res.Warning+". Unraid's Docker page could not be told about the update: "+err.Error(), ". ")
			}
		}
	}
	u.remember(res)
	u.mu.Lock()
	if u.active && u.job != nil && u.job.Name == res.Name {
		u.job.Result = &res
	} else if !u.active {
		// The Constat that started it is gone; show the result here.
		now := time.Now().UTC()
		u.job = &UpdateJob{Name: res.Name, Container: res.Name, Step: stepDone, StartedAt: sr.Plan.Started, FinishedAt: &now, Result: &res}
	}
	u.mu.Unlock()
	if sr.Recover {
		title, text := recoveredMessage(res)
		u.tell(res, title, text, res.Outcome != RecreateFailed)
		return
	}
	u.report(res)
}

// ResumeSelfUpdate looks for a self-update in progress or just finished at
// startup: waits for the helper, reports its result, or finishes an update
// that was cut off.
func (u *ContainerUpdater) ResumeSelfUpdate(ctx context.Context) {
	_, plan := os.Stat(selfPlanPath)
	_, result := os.Stat(selfResultPath)
	_, journal := os.Stat(selfJournalPath)
	if plan != nil && result != nil && journal != nil {
		return
	}
	safeGo("self-update-resume", func() {
		self := ""
		for try := 0; try < 30 && self == ""; try++ {
			if self = u.selfName(ctx); self == "" {
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
		}
		if self == "" {
			log.Printf("Update: a self-update needs finishing, but Constat cannot tell which container it runs in")
			return
		}
		if err := u.claim(self, StepVerify); err == nil {
			defer u.release()
		}
		u.awaitSelfHelper(ctx, self)
	})
}

// ---- the helper ----

// selfHelperMain is the whole program when it runs as the helper.
func selfHelperMain(args []string) int {
	recovery := len(args) > 0 && args[0] == "recover"
	log.SetPrefix("[constat-updater] ")
	if _, err := os.Stat(selfResultPath); err == nil {
		return 0 // done before a restart of the host; Constat reports it
	}
	if _, err := os.Stat(selfJournalPath); err == nil {
		recovery = true // started again after being cut off halfway
	}
	var plan selfPlan
	if err := readJSONFile(selfPlanPath, &plan); err != nil && !recovery {
		log.Printf("cannot read %s: %v", selfPlanPath, err)
		return 1
	}
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		log.Printf("docker: %v", err)
		return 1
	}
	defer cli.Close()
	ctx := context.Background()
	rec := NewRecreator(cli)
	rec.journalPath = selfJournalPath
	rec.guard = guardDockerHost(cli.DaemonHost())
	rec.logs = func(id string) string { return lastLogLines(ctx, cli, id, 15) }
	if host, err := os.Hostname(); err == nil {
		if me, err := cli.ContainerInspect(ctx, host); err == nil {
			rec.selfID = me.ID // the helper must not replace itself
		}
	}

	out := selfResult{Plan: plan, Recover: recovery}
	if recovery {
		results := rec.Recover(ctx)
		out.Result = RecreateResult{Name: plan.Name, Outcome: RecreateDone}
		for _, r := range results {
			if plan.Name == "" || r.Name == plan.Name {
				out.Result = r
			}
		}
		if plan.Name == "" {
			out.Result.Name = "Constat"
		}
	} else {
		log.Printf("replacing %s with the new version of %s", plan.Name, plan.Ref)
		out.Result = rec.RecreateWithDependents(ctx, RecreateRequest{Name: plan.Name})
	}
	out.Result.Image, out.Result.Digest = plan.Ref, plan.Digest
	if out.Result.Outcome != RecreateDone && out.Result.Outcome != RecreateUnchanged && plan.OldImage != "" && plan.Ref != "" {
		// The new version is given up on: the image name points at the old
		// one again, so a later recreate does not pick it up.
		if err := cli.ImageTag(ctx, plan.OldImage, plan.Ref); err != nil {
			log.Printf("could not point %s back at the previous image: %v", plan.Ref, err)
		}
	}
	out.Finished = time.Now().UTC()
	log.Printf("%s: %s %s", plan.Name, out.Result.Outcome, out.Result.Error)
	raw, _ := json.MarshalIndent(out, "", "  ")
	if err := durableWriteFile(selfResultPath, raw, 0600); err != nil {
		log.Printf("cannot write %s: %v", selfResultPath, err)
		return 1
	}
	return 0
}

// lastLogLines returns the last lines a container wrote.
func lastLogLines(_ context.Context, cli *client.Client, id string, n int) string {
	app := &App{docker: cli}
	return app.fetchLastLogLines(id, n)
}
