package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Recreator replaces a container with a new one that has the same settings,
// optionally on a newer image.
//
// The old container is kept, under another name, until the new one has
// proved that it works:
//
//  1. pull the image, if asked to
//  2. rename the old container out of the way and create the new one. A
//     setting Docker refuses shows up here, while the old one still runs.
//  3. stop the old one, start the new one, wait until it is healthy
//  4. remove the old one, or put it back if anything went wrong
//
// Volumes are never removed. Every run is written to a journal first, so
// Recover can finish or undo it if Constat is stopped halfway.
type Recreator struct {
	docker recreateDocker

	// registryAuth returns the encoded credentials for an image, or "".
	registryAuth func(ref string) string
	// suppress mutes auto-restart and sequence reactions for a container
	// while it is being replaced.
	suppress func(name string, d time.Duration)
	// begin is called when the image is in place and the swap is about to
	// start. An error means nothing is touched.
	begin func(ctx context.Context) error
	// guard refuses containers Constat needs to reach Docker at all.
	guard func(info container.InspectResponse) error
	// progress reports which step a container is at.
	progress func(name string, step RecreateStep)
	// logs returns the last log lines of a container.
	logs func(id string) string
	// selfID is Constat's own container, which can not replace itself.
	selfID string
	// journalPath is where runs in progress are recorded. Empty = off.
	journalPath string

	stableFor      time.Duration // how long a container without healthcheck must stay up
	unhealthyGrace time.Duration // how long "unhealthy" may last before it counts
	poll           time.Duration

	mu   sync.Mutex
	busy map[string]bool

	journalMu sync.Mutex
}

// recreateDocker is the part of the Docker client the Recreator uses.
type recreateDocker interface {
	ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error)
	ContainerList(ctx context.Context, opts container.ListOptions) ([]container.Summary, error)
	ContainerCreate(ctx context.Context, cfg *container.Config, host *container.HostConfig, net *network.NetworkingConfig, platform *ocispec.Platform, name string) (container.CreateResponse, error)
	ContainerRename(ctx context.Context, id, newName string) error
	ContainerStart(ctx context.Context, id string, opts container.StartOptions) error
	ContainerStop(ctx context.Context, id string, opts container.StopOptions) error
	ContainerRestart(ctx context.Context, id string, opts container.StopOptions) error
	ContainerRemove(ctx context.Context, id string, opts container.RemoveOptions) error
	NetworkConnect(ctx context.Context, networkID, containerID string, cfg *network.EndpointSettings) error
	NetworkDisconnect(ctx context.Context, networkID, containerID string, force bool) error
	ImageInspect(ctx context.Context, ref string, opts ...client.ImageInspectOption) (image.InspectResponse, error)
	ImagePull(ctx context.Context, ref string, opts image.PullOptions) (io.ReadCloser, error)
	ImageTag(ctx context.Context, source, target string) error
}

const (
	backupSuffix = "-constat-old"
	failedSuffix = "-constat-failed"

	pullTimeout     = 30 * time.Minute
	dockerTimeout   = 60 * time.Second
	suppressPadding = 2 * time.Minute
	maxHealthWait   = 30 * time.Minute
)

// RecreateRequest says which container to replace and how.
//
// The new container uses whatever the image name points at on this host, as
// docker run and docker compose do. If a newer image has been pulled since
// the container was made, it gets that one even without Pull;
// RecreateResult shows both image IDs.
type RecreateRequest struct {
	Name string
	// Pull fetches the newest version of the container's image first. If
	// there is nothing newer, the container is left alone.
	Pull bool
	// Repoint maps the ID of a container this one shares a network with to
	// the ID of its replacement.
	Repoint map[string]string
	// Start starts the new container even if the old one was stopped.
	Start bool
	// LeaveDependents leaves the containers that share its network to
	// something else that looks after them.
	LeaveDependents bool
}

// RecreateStep is what is being done to a container right now.
type RecreateStep string

const (
	StepPull     RecreateStep = "downloading"
	StepReplace  RecreateStep = "replacing"
	StepVerify   RecreateStep = "checking"
	StepRollBack RecreateStep = "rolling-back"
)

type RecreateOutcome string

const (
	RecreateDone       RecreateOutcome = "recreated"
	RecreateUnchanged  RecreateOutcome = "unchanged"   // nothing newer to install
	RecreateRefused    RecreateOutcome = "refused"     // nothing was touched
	RecreateRolledBack RecreateOutcome = "rolled-back" // old container is back as it was
	RecreateFailed     RecreateOutcome = "failed"      // needs a person, see Error
)

// RecreateResult describes what happened.
type RecreateResult struct {
	Name       string          `json:"name"`
	Outcome    RecreateOutcome `json:"outcome"`
	Error      string          `json:"error,omitempty"`
	Warning    string          `json:"warning,omitempty"`
	Log        string          `json:"log,omitempty"` // last lines from a new container that did not work
	OldID      string          `json:"oldId,omitempty"`
	NewID      string          `json:"newId,omitempty"`
	OldImageID string          `json:"oldImageId,omitempty"`
	NewImageID string          `json:"newImageId,omitempty"`
	// Stopped: it was not running, so the new one is not started or checked.
	Stopped bool `json:"stopped,omitempty"`
	// Image and Digest say what was downloaded, if anything.
	Image  string `json:"image,omitempty"`
	Digest string `json:"digest,omitempty"`
	// Interrupted is true when the old container was stopped along the
	// way, also if it is running again now. Containers that share its
	// network have lost it and need a restart.
	Interrupted bool             `json:"interrupted,omitempty"`
	Dependents  []RecreateResult `json:"dependents,omitempty"`
}

func NewRecreator(docker recreateDocker) *Recreator {
	return &Recreator{
		docker:         docker,
		stableFor:      20 * time.Second,
		unhealthyGrace: 90 * time.Second,
		poll:           time.Second,
		busy:           make(map[string]bool),
	}
}

// RecreateWithDependents replaces a container and then every container that
// shares its network, IPC or PID namespace. Those point at the old
// container's ID, so without this they are left with no network.
func (r *Recreator) RecreateWithDependents(ctx context.Context, req RecreateRequest) RecreateResult {
	res, deps := r.recreate(ctx, req, true)
	if len(deps) == 0 {
		return res
	}
	// From here the parent has been replaced or restarted, so its
	// dependents must be looked after even if the caller went away.
	ctx = context.WithoutCancel(ctx)
	switch {
	case res.Outcome == RecreateDone:
		for _, d := range deps {
			// Start: it may have stopped when it lost its network.
			res.Dependents = append(res.Dependents, r.RecreateWithDependents(ctx, RecreateRequest{
				Name:    d.name,
				Start:   d.running,
				Repoint: map[string]string{res.OldID: res.NewID},
			}))
		}
	case res.Outcome == RecreateRolledBack && res.Interrupted:
		// Same ID, new network namespace: a restart joins it again.
		for _, d := range deps {
			if d.running {
				res.Dependents = append(res.Dependents, r.rejoin(ctx, d))
			}
		}
	}
	if res.Outcome == RecreateDone || res.Outcome == RecreateRolledBack {
		// What did not work stays in the journal and is tried again before
		// the next update and at the next start.
		r.dependentsLeft(req.Name, notMoved(res.Dependents))
	}
	return res
}

func notMoved(deps []RecreateResult) map[string]bool {
	left := make(map[string]bool)
	for _, d := range deps {
		if d.Outcome == RecreateRefused || d.Outcome == RecreateFailed {
			left[d.Name] = true
		}
	}
	return left
}

// Recreate replaces one container.
func (r *Recreator) Recreate(ctx context.Context, req RecreateRequest) RecreateResult {
	res, _ := r.recreate(ctx, req, false)
	return res
}

// recreate replaces a container. It returns the containers that share its
// network as they were right before the swap.
func (r *Recreator) recreate(ctx context.Context, req RecreateRequest, withDeps bool) (RecreateResult, []dependent) {
	no := func(err error) (RecreateResult, []dependent) { return refused(req.Name, err), nil }
	if !r.claim(req.Name) {
		return no(errors.New("already being replaced"))
	}
	defer r.release(req.Name)

	// Finish what an earlier attempt left behind, if anything.
	if err := r.recoverFirst(ctx, req.Name); err != nil {
		return no(err)
	}
	info, deps, err := r.inspectAll(ctx, req, withDeps)
	if err != nil {
		return no(err)
	}
	for _, d := range deps {
		if err := r.recoverFirst(ctx, d.name); err != nil {
			return no(fmt.Errorf("%s, which shares its network: %w", d.name, err))
		}
	}
	res := RecreateResult{Name: req.Name, OldID: info.ID, OldImageID: info.Image}

	tagBefore := r.imageID(ctx, info.Config.Image)
	if req.Pull {
		if err := checkPullable(info.Config.Image, info.Image); err != nil {
			return no(err)
		}
		r.step(req.Name, StepPull)
		digest, err := r.pull(ctx, info.Config.Image)
		if err != nil {
			return no(fmt.Errorf("pull %s: %w", info.Config.Image, err))
		}
		res.Image, res.Digest = info.Config.Image, digest
	}
	ref, newImage := r.localImage(ctx, info)
	res.NewImageID = newImage
	if req.Pull && newImage == info.Image && len(req.Repoint) == 0 {
		res.Outcome = RecreateUnchanged
		return res, nil
	}
	// putTagBack undoes the pull, so that a later recreate does not pick
	// up the image that was just given up on.
	putTagBack := func() {
		if req.Pull && tagBefore != "" && tagBefore != newImage {
			if err := r.docker.ImageTag(context.WithoutCancel(ctx), tagBefore, ref); err != nil {
				log.Printf("Recreate: %s: could not point %s back at the previous image: %v", req.Name, ref, err)
			}
		}
	}

	if r.begin != nil {
		if err := r.begin(ctx); err != nil {
			putTagBack()
			return no(err)
		}
	}
	// The download may have taken a long time. Go by what is true now.
	before := info.ID
	info, deps, err = r.inspectAll(ctx, req, withDeps)
	if err == nil && info.ID != before {
		err = errors.New("something else replaced the container in the meantime")
	}
	var spec *createSpec
	if err == nil {
		spec, err = r.buildSpec(ctx, info, ref, newImage, req.Repoint)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		putTagBack()
		return no(err)
	}

	// Nothing has been touched so far. From here on the run is carried
	// through to a working container, even if the caller goes away.
	ctx = context.WithoutCancel(ctx)
	run := &recreateRun{
		Name:       req.Name,
		OldID:      info.ID,
		WasRunning: info.State.Running || req.Start,
		Repointed:  len(req.Repoint) > 0,
		WasHealthy: info.State.Health == nil || info.State.Health.Status != container.Unhealthy,
	}
	for _, d := range deps {
		run.Dependents = append(run.Dependents, runDependent{Name: d.name, Running: d.running})
	}
	if err := r.journal(run); err != nil {
		putTagBack()
		return no(fmt.Errorf("cannot write the journal: %w", err))
	}
	if r.suppress != nil {
		d := stopWait(info.Config) + 2*dockerTimeout + suppressPadding + r.healthLimit(info.Config.Healthcheck)
		r.suppress(req.Name, d)
		for _, dep := range deps {
			r.suppress(dep.name, d)
		}
	}

	r.step(req.Name, StepReplace)
	err = r.replace(ctx, run, info, spec)
	res.NewID = run.NewID
	res.Interrupted = run.stopped
	if err != nil && run.started && r.logs != nil {
		res.Log = r.logs(run.NewID)
	}
	if err != nil && run.started && run.Repointed {
		// The old one shares a network with a container that is gone, so it
		// cannot run again. The new one is the better of the two.
		res.Warning = err.Error()
		log.Printf("Recreate: %s: kept, although %v", req.Name, err)
		err = nil
	}
	if err == nil {
		res.Outcome, res.Stopped = RecreateDone, !run.WasRunning
		log.Printf("Recreate: %s replaced (%s -> %s)", req.Name, shortID(run.OldID), shortID(run.NewID))
		if err := r.finish(ctx, run); err != nil {
			res.Warning = strings.TrimPrefix(res.Warning+". "+err.Error(), ". ")
			log.Printf("Recreate: %s: %v", req.Name, err)
		}
		return res, deps
	}

	log.Printf("Recreate: %s failed, putting the old container back: %v", req.Name, err)
	res.Error = err.Error()
	r.step(req.Name, StepRollBack)
	putTagBack()
	if undoErr := r.rollBack(ctx, run); undoErr != nil {
		res.Outcome = RecreateFailed
		res.Error = fmt.Sprintf("%v. The old container could not be put back: %v", err, undoErr)
		log.Printf("Recreate: %s: rollback failed: %v", req.Name, undoErr)
		return res, deps
	}
	res.Outcome = RecreateRolledBack
	res.Warning = run.leftover
	res.NewID = ""
	return res, deps
}

// recoverFirst settles what an earlier attempt on a container left behind.
func (r *Recreator) recoverFirst(ctx context.Context, name string) error {
	runs, err := r.readJournal()
	if err != nil {
		return fmt.Errorf("cannot read the journal: %w", err)
	}
	if run := runs[name]; run != nil {
		if err := r.recoverRun(context.WithoutCancel(ctx), run); err != nil {
			return fmt.Errorf("an earlier attempt could not be cleaned up: %w", err)
		}
	}
	return nil
}

// inspectAll reads a container and the ones that share its network, and
// refuses if any of them cannot be replaced.
func (r *Recreator) inspectAll(ctx context.Context, req RecreateRequest, withDeps bool) (container.InspectResponse, []dependent, error) {
	info, err := r.docker.ContainerInspect(ctx, req.Name)
	if err != nil {
		return info, nil, fmt.Errorf("cannot read the container: %w", err)
	}
	if err := r.check(ctx, req, info); err != nil {
		return info, nil, err
	}
	if !withDeps {
		return info, nil, nil
	}
	deps, err := r.checkDependents(ctx, info.ID, req.LeaveDependents)
	if err != nil || req.LeaveDependents {
		return info, nil, err
	}
	return info, deps, nil
}

// checkDependents lists the containers that share id's network. Once id is
// gone they can not start again, so a problem with one of them has to show
// up before anything is touched. With left set, something else moves them,
// and it only matters that Constat does not cut itself off.
func (r *Recreator) checkDependents(ctx context.Context, id string, left bool) ([]dependent, error) {
	deps, err := r.dependents(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("cannot tell which containers share its network: %w", err)
	}
	for _, d := range deps {
		info, err := r.docker.ContainerInspect(ctx, d.id)
		if err == nil {
			if err = r.checkProtected(info); err != nil {
				return nil, fmt.Errorf("%s uses its network: %w", d.name, err)
			}
		}
		if err == nil && !left {
			same := map[string]string{id: id}
			if err = r.check(ctx, RecreateRequest{Name: d.name, Repoint: same}, info); err == nil {
				ref, img := r.localImage(ctx, info)
				_, err = r.buildSpec(ctx, info, ref, img, same)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s uses its network and could not be moved along: %w", d.name, err)
		}
		if _, err := r.checkDependents(ctx, d.id, left); err != nil {
			return nil, err
		}
	}
	return deps, nil
}

// checkProtected refuses the containers Constat itself depends on.
func (r *Recreator) checkProtected(info container.InspectResponse) error {
	if r.selfID != "" && info.ContainerJSONBase != nil && info.ID == r.selfID {
		return errors.New("Constat cannot replace its own container")
	}
	if r.guard != nil {
		return r.guard(info)
	}
	return nil
}

// localImage returns the image a new container would be made from.
func (r *Recreator) localImage(ctx context.Context, info container.InspectResponse) (ref, id string) {
	if id := r.imageID(ctx, info.Config.Image); id != "" {
		return info.Config.Image, id
	}
	// The tag is gone from this host. The container still holds the image
	// itself.
	return info.Image, info.Image
}

func (r *Recreator) buildSpec(ctx context.Context, info container.InspectResponse, ref, newImage string, repoint map[string]string) (*createSpec, error) {
	var oldImg *image.InspectResponse
	if newImage != info.Image {
		if img, err := r.docker.ImageInspect(ctx, info.Image); err == nil {
			oldImg = &img
		}
	}
	spec, err := specFromInspect(info, ref, newImage, oldImg, repoint)
	if err == nil && newImage != info.Image {
		r.updateComposeLabel(ctx, info, spec, newImage)
	}
	return spec, err
}

// check refuses containers that cannot be replaced safely. It runs before
// anything is touched.
func (r *Recreator) check(ctx context.Context, req RecreateRequest, info container.InspectResponse) error {
	if info.ContainerJSONBase == nil || info.State == nil || info.Config == nil || info.HostConfig == nil {
		return errors.New("docker returned an incomplete description of the container")
	}
	if strings.TrimPrefix(info.Name, "/") != req.Name {
		return fmt.Errorf("the container is called %s", strings.TrimPrefix(info.Name, "/"))
	}
	if err := r.checkProtected(info); err != nil {
		return err
	}
	if info.HostConfig.AutoRemove {
		return errors.New("started with --rm, so Docker deletes it when it stops and there would be no way back")
	}
	if info.Config.Labels["com.docker.swarm.task.id"] != "" {
		return errors.New("managed by Docker Swarm")
	}
	switch {
	case info.State.Paused:
		return errors.New("the container is paused")
	case info.State.Restarting && len(req.Repoint) == 0: // moving to a new network may be what it needs
		return errors.New("the container is restarting")
	case info.State.Dead:
		return errors.New("docker could not fully remove this container earlier (state dead)")
	}
	leftovers := []string{req.Name + backupSuffix, req.Name + failedSuffix}
	if runs, err := r.readJournal(); err == nil && runs[req.Name] != nil {
		leftovers = nil // ours, and cleaned up before the swap
	}
	for _, n := range leftovers {
		_, err := r.docker.ContainerInspect(ctx, n)
		if err == nil {
			return fmt.Errorf("%s is left over from an earlier attempt. Check it and remove it first", n)
		}
		if !errdefs.IsNotFound(err) {
			return fmt.Errorf("cannot check for %s: %w", n, err)
		}
	}
	for _, id := range namespaceTargets(info.HostConfig) {
		if to, ok := req.Repoint[id]; ok {
			id = to
		}
		target, err := r.docker.ContainerInspect(ctx, id)
		if err != nil {
			return fmt.Errorf("the container it shares a network with (%s) cannot be found: %w", shortID(id), err)
		}
		if (info.State.Running || req.Start) && (target.State == nil || !target.State.Running) {
			return fmt.Errorf("%s, which it shares a network with, is not running", strings.TrimPrefix(target.Name, "/"))
		}
	}
	return nil
}

// replace does the swap. The journal entry is already written. On error the
// caller rolls back, whatever point was reached.
func (r *Recreator) replace(ctx context.Context, run *recreateRun, info container.InspectResponse, spec *createSpec) error {
	if err := r.rename(ctx, run.OldID, run.Name+backupSuffix); err != nil {
		return fmt.Errorf("rename the old container: %w", err)
	}

	cctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	created, err := r.docker.ContainerCreate(cctx, spec.config, spec.host, spec.primary, nil, run.Name)
	if err != nil {
		return fmt.Errorf("create the new container: %w", err)
	}
	run.NewID = created.ID
	if err := r.journal(run); err != nil {
		return fmt.Errorf("write the journal: %w", err)
	}
	if spec.dropPrimary != "" {
		if err := r.docker.NetworkDisconnect(cctx, spec.dropPrimary, run.NewID, true); err != nil {
			return fmt.Errorf("leave network %s: %w", spec.dropPrimary, err)
		}
	}
	for name, ep := range spec.extra {
		if err := r.docker.NetworkConnect(cctx, name, run.NewID, ep); err != nil {
			return fmt.Errorf("join network %s: %w", name, err)
		}
	}
	if !run.WasRunning {
		// Was stopped, stays stopped. Unless someone started it just now.
		if old, err := r.docker.ContainerInspect(ctx, run.OldID); err != nil || old.State == nil || old.State.Running {
			return errors.New("the container was started at the same time")
		}
		return nil
	}

	// Set before the call: a stop that fails halfway may still have
	// stopped it.
	run.stopped = true
	if err := r.stop(ctx, run.OldID, info.Config); err != nil {
		return fmt.Errorf("stop the old container: %w", err)
	}
	sctx, scancel := context.WithTimeout(ctx, dockerTimeout)
	defer scancel()
	if err := r.docker.ContainerStart(sctx, run.NewID, container.StartOptions{}); err != nil {
		return fmt.Errorf("start the new container: %w", err)
	}
	run.started = true
	r.step(run.Name, StepVerify)
	if err := r.verify(ctx, run.NewID, run.WasHealthy); err != nil {
		return fmt.Errorf("the new container does not work: %w", err)
	}
	return nil
}

// finish removes the old container. The new one works, so a problem here is
// only a warning.
func (r *Recreator) finish(ctx context.Context, run *recreateRun) error {
	run.Verified = true
	if err := r.journal(run); err != nil {
		log.Printf("Recreate: %s: journal: %v", run.Name, err)
	}
	// After a restart of the server Docker may have started both.
	if old, err := r.docker.ContainerInspect(ctx, run.OldID); err == nil && old.State != nil && (old.State.Running || old.State.Restarting) {
		if err := r.stop(ctx, run.OldID, old.Config); err != nil {
			return fmt.Errorf("the old container still runs as %s: %w", run.Name+backupSuffix, err)
		}
	}
	if err := r.remove(ctx, run.OldID); err != nil {
		return fmt.Errorf("the old container is still there as %s: %w", run.Name+backupSuffix, err)
	}
	r.settled(run)
	return nil
}

// errOldStart means the old container is back under its own name, but does
// not start.
var errOldStart = errors.New("it is back under its own name but does not start")

// rollBack puts the old container back under its own name and starts it if
// it was running. It can be repeated: steps already done are skipped.
func (r *Recreator) rollBack(ctx context.Context, run *recreateRun) error {
	if run.NewID == "" {
		// A create call that timed out may still have gone through.
		if cur, err := r.docker.ContainerInspect(ctx, run.Name); err == nil && cur.ID != run.OldID &&
			cur.State != nil && cur.State.Status == container.StateCreated {
			run.NewID = cur.ID
		}
	}
	if run.NewID != "" {
		// Stop it first, so ports and addresses are free again.
		if cur, err := r.docker.ContainerInspect(ctx, run.NewID); err == nil {
			if cur.State != nil && (cur.State.Running || cur.State.Restarting) {
				if err := r.stop(ctx, run.NewID, cur.Config); err != nil {
					return fmt.Errorf("stop the new container: %w", err)
				}
			}
			// Deleting a container makes Constat forget the statistics
			// kept under its name. Move it off the real name first.
			if strings.TrimPrefix(cur.Name, "/") == run.Name {
				if err := r.rename(ctx, run.NewID, run.Name+failedSuffix); err != nil {
					return fmt.Errorf("rename the new container: %w", err)
				}
			}
		} else if !errdefs.IsNotFound(err) {
			return fmt.Errorf("read the new container: %w", err)
		}
	}

	old, err := r.docker.ContainerInspect(ctx, run.OldID)
	if err != nil {
		return fmt.Errorf("read the old container: %w", err)
	}
	if strings.TrimPrefix(old.Name, "/") != run.Name {
		if err := r.rename(ctx, run.OldID, run.Name); err != nil {
			return fmt.Errorf("it is still there as %s: %w", strings.TrimPrefix(old.Name, "/"), err)
		}
	}
	if run.WasRunning && !old.State.Running {
		sctx, cancel := context.WithTimeout(ctx, dockerTimeout)
		defer cancel()
		if err := r.docker.ContainerStart(sctx, run.OldID, container.StartOptions{}); err != nil {
			return fmt.Errorf("%w: %w", errOldStart, err)
		}
	}
	if run.NewID != "" {
		if err := r.remove(ctx, run.NewID); err != nil {
			// The container itself is fine. The journal entry stays, so the
			// next attempt or the next start of Constat removes it.
			run.leftover = fmt.Sprintf("the failed new container is still there as %s: %v", run.Name+failedSuffix, err)
			log.Printf("Recreate: %s: %s", run.Name, run.leftover)
			return nil
		}
	}
	r.settled(run)
	return nil
}

// verify waits until a newly started container works. With a healthcheck
// that means healthy, without one that it stays up for a while. When the
// old container was unhealthy too, its healthcheck says nothing about the
// new one, and staying up is enough.
func (r *Recreator) verify(ctx context.Context, id string, useHealth bool) error {
	start := time.Now()
	var unhealthySince time.Time
	var limit time.Duration
	failures := 0
	for {
		ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
		info, err := r.docker.ContainerInspect(ictx, id)
		cancel()
		if err != nil {
			if errdefs.IsNotFound(err) {
				return errors.New("it disappeared")
			}
			if failures++; failures >= 10 {
				return fmt.Errorf("cannot read its state: %w", err)
			}
			time.Sleep(r.poll)
			continue
		}
		failures = 0
		if limit == 0 {
			limit = r.healthLimit(info.Config.Healthcheck)
		}
		st := info.State
		hasHealth := useHealth && st.Health != nil && st.Health.Status != container.NoHealthcheck
		if !st.Running && !st.Restarting {
			return fmt.Errorf("it stopped with exit code %d", st.ExitCode)
		}

		if !hasHealth {
			if info.RestartCount > 0 || st.Restarting {
				return fmt.Errorf("it keeps stopping (exit code %d)", st.ExitCode)
			}
			if time.Since(start) >= r.stableFor {
				return nil
			}
			time.Sleep(r.poll)
			continue
		}

		if info.RestartCount >= 3 {
			return fmt.Errorf("it keeps stopping (exit code %d)", st.ExitCode)
		}
		switch st.Health.Status {
		case container.Healthy:
			return nil
		case container.Unhealthy:
			if unhealthySince.IsZero() {
				unhealthySince = time.Now()
			}
			if time.Since(unhealthySince) >= r.unhealthyGrace {
				return errors.New(strings.TrimSuffix(formatUnhealthyMsg(st.Health.Log), ": "))
			}
		default:
			unhealthySince = time.Time{}
		}
		if time.Since(start) >= limit {
			return fmt.Errorf("it was not healthy after %s", limit.Round(time.Second))
		}
		time.Sleep(r.poll)
	}
}

// healthLimit is the longest Docker can need to decide whether a container
// is healthy, plus the grace time.
func (r *Recreator) healthLimit(h *container.HealthConfig) time.Duration {
	if h == nil {
		return r.stableFor + r.unhealthyGrace
	}
	interval, timeout, retries := h.Interval, h.Timeout, h.Retries
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if retries <= 0 {
		retries = 3
	}
	d := h.StartPeriod + time.Duration(retries+1)*(interval+timeout) + r.unhealthyGrace
	if d > maxHealthWait {
		d = max(maxHealthWait, h.StartPeriod+r.unhealthyGrace)
	}
	return d
}

// ---- dependents ----

type dependent struct {
	id, name string
	running  bool
}

// dependents lists the containers that share a namespace with id.
func (r *Recreator) dependents(ctx context.Context, id string) ([]dependent, error) {
	list, err := r.docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	var out []dependent
	for _, c := range list {
		if c.ID == id {
			continue
		}
		info, err := r.docker.ContainerInspect(ctx, c.ID)
		if errdefs.IsNotFound(err) {
			continue // removed since the list was made
		}
		if err != nil {
			return nil, err
		}
		for _, t := range namespaceTargets(info.HostConfig) {
			if t == id {
				out = append(out, dependent{id: c.ID, name: strings.TrimPrefix(info.Name, "/"), running: info.State != nil && info.State.Running})
				break
			}
		}
	}
	return out, nil
}

func (r *Recreator) rejoin(ctx context.Context, d dependent) RecreateResult {
	res := RecreateResult{Name: d.name, OldID: d.id, Outcome: RecreateUnchanged, Interrupted: true}
	rctx, cancel := context.WithTimeout(ctx, 2*dockerTimeout)
	defer cancel()
	if err := r.docker.ContainerRestart(rctx, d.id, container.StopOptions{}); err != nil {
		res.Outcome = RecreateFailed
		res.Error = fmt.Sprintf("restart to get its network back: %v", err)
	}
	return res
}

// ---- image ----

func (r *Recreator) imageID(ctx context.Context, ref string) string {
	img, err := r.docker.ImageInspect(ctx, ref)
	if err != nil {
		return ""
	}
	return img.ID
}

const composeImageLabel = "com.docker.compose.image"

// updateComposeLabel changes the note compose keeps of which image a
// container was made from. With the old one there, the next "docker compose
// up" would recreate the container again.
//
// Compose writes the image ID, or, with Docker's containerd image store,
// the digest of the manifest for this platform. The current label shows
// which of the two it is.
func (r *Recreator) updateComposeLabel(ctx context.Context, info container.InspectResponse, spec *createSpec, newImage string) {
	note := spec.config.Labels[composeImageLabel]
	if note == "" {
		return
	}
	cur := info.ImageManifestDescriptor
	if note == info.Image || cur == nil || note != cur.Digest.String() {
		spec.config.Labels[composeImageLabel] = newImage
		return
	}
	img, err := r.docker.ImageInspect(ctx, newImage, client.ImageInspectWithManifests(true))
	if err != nil {
		return // at worst compose recreates it once more
	}
	for _, m := range img.Manifests {
		if m.Kind != image.ManifestKindImage || !m.Available || m.ImageData == nil {
			continue
		}
		p := m.ImageData.Platform
		if cur.Platform == nil || (p.OS == cur.Platform.OS && p.Architecture == cur.Platform.Architecture && p.Variant == cur.Platform.Variant) {
			spec.config.Labels[composeImageLabel] = m.ID
			return
		}
	}
}

// checkPullable refuses image names that cannot get any newer.
func checkPullable(ref, currentID string) error {
	if strings.Contains(ref, "@sha256:") {
		return errors.New("the image is pinned to one exact version (digest)")
	}
	if strings.HasPrefix(ref, "sha256:") || (imageIDForm.MatchString(ref) && strings.HasPrefix(currentID, "sha256:"+ref)) {
		return errors.New("the container was created without an image name, so there is nothing to look up")
	}
	return nil
}

// imageIDForm matches a full or shortened image ID without its prefix.
var imageIDForm = regexp.MustCompile(`^[0-9a-f]{6,64}$`)

// pull returns the digest the registry gave for the image.
func (r *Recreator) pull(ctx context.Context, ref string) (string, error) {
	auth := ""
	if r.registryAuth != nil {
		auth = r.registryAuth(ref)
	}
	digest, err := r.pullWith(ctx, ref, auth)
	if err != nil && auth != "" && isAuthRejection(err) {
		// A login for one package can be refused for another that is public.
		digest, err = r.pullWith(ctx, ref, "")
	}
	return digest, err
}

func (r *Recreator) pullWith(ctx context.Context, ref, auth string) (digest string, err error) {
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	body, err := r.docker.ImagePull(ctx, ref, image.PullOptions{RegistryAuth: auth})
	if err != nil {
		return "", err
	}
	defer body.Close()
	// The request succeeds right away; what goes wrong later is reported
	// inside the stream.
	dec := json.NewDecoder(body)
	for {
		var msg struct {
			Error  string `json:"error"`
			Status string `json:"status"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return digest, nil
		} else if err != nil {
			return "", err
		}
		if msg.Error != "" {
			return "", errors.New(msg.Error)
		}
		if d, ok := strings.CutPrefix(msg.Status, "Digest: "); ok {
			digest = strings.TrimSpace(d)
		}
	}
}

// ---- journal ----

// recreateRun is one replacement in progress, as kept in the journal.
type recreateRun struct {
	Name       string `json:"name"`
	OldID      string `json:"oldId"`
	NewID      string `json:"newId,omitempty"`
	WasRunning bool   `json:"wasRunning"`
	WasHealthy bool   `json:"wasHealthy"`
	Verified   bool   `json:"verified,omitempty"` // the new container works, only cleanup is left
	// Repointed: the old container shares a network with one that has been
	// replaced, so there is no way back to it.
	Repointed bool `json:"repointed,omitempty"`
	// Dependents share this container's network and are seen to once the
	// container itself is settled.
	Dependents []runDependent `json:"dependents,omitempty"`
	Settled    bool           `json:"settled,omitempty"`

	stopped  bool
	started  bool
	leftover string
}

type runDependent struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
}

// Interrupted lists the containers Recover has work to do on, the one that
// was being updated first and the ones that share its network after it.
func (r *Recreator) Interrupted() ([]string, error) {
	runs, err := r.readJournal()
	if err != nil {
		return nil, err
	}
	var names []string
	order := recoverOrder(runs)
	slices.Reverse(order)
	for _, name := range order {
		names = append(names, name)
		for _, d := range runs[name].Dependents {
			names = append(names, d.Name)
		}
	}
	return names, nil
}

// recoverOrder puts half-moved dependents first: the container they belong
// to looks after the rest of them when its own turn comes.
func recoverOrder(runs map[string]*recreateRun) []string {
	names := make([]string, 0, len(runs))
	for name := range runs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if a, b := runs[names[i]].Repointed, runs[names[j]].Repointed; a != b {
			return a
		}
		return names[i] < names[j]
	})
	return names
}

// Recover deals with runs that were cut short because Constat or the server
// stopped. Call it at startup, before anything else can recreate. What it
// could not fix stays in the journal, so it can be called again.
func (r *Recreator) Recover(ctx context.Context) []RecreateResult {
	var out []RecreateResult
	runs, err := r.readJournal()
	if err != nil {
		log.Printf("Recreate: cannot read the journal, looking at the containers instead: %v", err)
		runs, out = r.salvage(ctx)
	}
	for _, name := range recoverOrder(runs) {
		run := runs[name]
		if !r.claim(name) {
			continue
		}
		err := r.recoverRun(ctx, run)
		r.release(name)
		res := RecreateResult{Name: name, OldID: run.OldID, Outcome: RecreateDone}
		if err != nil {
			res.Outcome, res.Error = RecreateFailed, err.Error()
			log.Printf("Recreate: %s was interrupted earlier and could not be cleaned up: %v", name, err)
		} else if cur, ierr := r.docker.ContainerInspect(ctx, name); ierr == nil && cur.ID == run.OldID {
			res.Outcome = RecreateRolledBack
		}
		if err != nil || !run.Repointed {
			out = append(out, res)
		}
	}
	return out
}

// salvage rebuilds what it can of an unreadable journal from the names the
// containers were given. Where both the old and a new container exist, only
// a person can tell which one to keep.
func (r *Recreator) salvage(ctx context.Context) (map[string]*recreateRun, []RecreateResult) {
	runs := make(map[string]*recreateRun)
	if err := os.Rename(r.journalPath, r.journalPath+".bad"); err != nil {
		log.Printf("Recreate: put the journal aside: %v", err)
	}
	list, err := r.docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		log.Printf("Recreate: list containers: %v", err)
		return runs, nil
	}
	ids := make(map[string]string)
	for _, c := range list {
		if len(c.Names) > 0 {
			ids[strings.TrimPrefix(c.Names[0], "/")] = c.ID
		}
	}
	var out []RecreateResult
	for old, id := range ids {
		name, ok := strings.CutSuffix(old, backupSuffix)
		if !ok {
			continue
		}
		if ids[name] != "" {
			out = append(out, RecreateResult{Name: name, OldID: id, Outcome: RecreateFailed,
				Error: fmt.Sprintf("the record of an interrupted update was damaged. Both %s and the previous version, %s, exist. Check them and remove the one you do not need", name, old)})
			continue
		}
		run := &recreateRun{Name: name, OldID: id, NewID: ids[name+failedSuffix], WasRunning: true, WasHealthy: true}
		if err := r.journal(run); err != nil {
			log.Printf("Recreate: %s: journal: %v", name, err)
		}
		runs[name] = run
	}
	return runs, out
}

func (r *Recreator) recoverRun(ctx context.Context, run *recreateRun) error {
	if !run.Settled {
		if err := r.recoverSwap(ctx, run); err != nil {
			return err
		}
	}
	if len(run.Dependents) == 0 {
		return nil
	}
	left, err := r.recoverDependents(ctx, run)
	r.dependentsLeft(run.Name, left)
	return err
}

// recoverDependents gives the containers that shared the network of an
// interrupted one their network back. It returns the ones it could not help.
func (r *Recreator) recoverDependents(ctx context.Context, run *recreateRun) (map[string]bool, error) {
	left := make(map[string]bool)
	for _, d := range run.Dependents {
		left[d.Name] = true
	}
	cur, err := r.docker.ContainerInspect(ctx, run.Name)
	if err != nil {
		return left, fmt.Errorf("cannot look after the containers that share its network: %w", err)
	}
	if run.WasRunning && cur.State != nil && !cur.State.Running {
		// The server went down too. Nothing can join its network until it runs.
		sctx, cancel := context.WithTimeout(ctx, dockerTimeout)
		err := r.docker.ContainerStart(sctx, cur.ID, container.StartOptions{})
		cancel()
		if err == nil {
			cur, err = r.docker.ContainerInspect(ctx, cur.ID)
		}
		if err != nil {
			return left, fmt.Errorf("cannot look after the containers that share its network: %w", err)
		}
	}
	var errs []error
	for _, d := range run.Dependents {
		info, err := r.docker.ContainerInspect(ctx, d.Name)
		if err != nil && !errdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
			continue
		}
		delete(left, d.Name)
		if err != nil {
			continue // removed since
		}
		failed := func(res RecreateResult) {
			if len(notMoved([]RecreateResult{res})) > 0 {
				left[d.Name] = true
				errs = append(errs, fmt.Errorf("%s: %s", d.Name, res.Error))
			}
		}
		for _, t := range namespaceTargets(info.HostConfig) {
			if t == run.OldID && cur.ID != run.OldID {
				res := r.RecreateWithDependents(ctx, RecreateRequest{
					Name: d.Name, Start: d.Running, Repoint: map[string]string{run.OldID: cur.ID},
				})
				log.Printf("Recreate: %s moved to the new %s: %s %s", d.Name, run.Name, res.Outcome, res.Error)
				failed(res)
				break
			}
			if t == cur.ID && d.Running && cur.State.Running && startedBefore(info.State, cur.State) {
				res := r.rejoin(ctx, dependent{id: info.ID, name: d.Name, running: true})
				log.Printf("Recreate: %s restarted to get its network back %s", d.Name, res.Error)
				failed(res)
				break
			}
		}
	}
	return left, errors.Join(errs...)
}

// startedBefore reports whether a is stopped or was started before b. A
// container that shares b's network has lost it then.
func startedBefore(a, b *container.State) bool {
	if a == nil || !a.Running {
		return true
	}
	ta, errA := time.Parse(time.RFC3339Nano, a.StartedAt)
	tb, errB := time.Parse(time.RFC3339Nano, b.StartedAt)
	return errA != nil || errB != nil || ta.Before(tb)
}

func (r *Recreator) recoverSwap(ctx context.Context, run *recreateRun) error {
	if _, err := r.docker.ContainerInspect(ctx, run.OldID); errdefs.IsNotFound(err) {
		r.settled(run) // nothing left to put back
		return nil
	} else if err != nil {
		return err
	}
	cur, err := r.docker.ContainerInspect(ctx, run.Name)
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	if err == nil && cur.ID != run.OldID {
		ours := cur.ID == run.NewID
		if run.NewID == "" && cur.State != nil && cur.State.Status == container.StateCreated {
			// Stopped between creating it and noting its ID.
			ours = true
			run.NewID = cur.ID
		}
		if !ours {
			r.journalDone(run.Name)
			return fmt.Errorf("something else has created %s since. The previous one is kept as %s", run.Name, run.Name+backupSuffix)
		}
		if run.Repointed && run.WasRunning && cur.State != nil && !cur.State.Running {
			sctx, cancel := context.WithTimeout(ctx, dockerTimeout)
			defer cancel()
			if old, err := r.docker.ContainerInspect(ctx, run.OldID); err == nil && old.State != nil && old.State.Running {
				if err := r.stop(ctx, run.OldID, old.Config); err != nil {
					return fmt.Errorf("stop the old container: %w", err)
				}
			}
			// Fails if the container it belongs to is down as well. That one
			// is next, and starts this one again.
			if err := r.docker.ContainerStart(sctx, run.NewID, container.StartOptions{}); err != nil {
				log.Printf("Recreate: %s: start the new container: %v", run.Name, err)
			}
		}
		if run.Verified || run.Repointed {
			return r.finish(ctx, run)
		}
		if cur.State != nil && cur.State.Running && r.verify(ctx, run.NewID, run.WasHealthy) == nil {
			log.Printf("Recreate: %s was interrupted earlier, the new container works", run.Name)
			return r.finish(ctx, run)
		}
	}
	log.Printf("Recreate: %s was interrupted earlier, putting the old container back", run.Name)
	err = r.rollBack(ctx, run)
	if run.Repointed && errors.Is(err, errOldStart) {
		// Expected. It is moved to the new network right after this.
		r.settled(run)
		return nil
	}
	return err
}

func (r *Recreator) readJournal() (map[string]*recreateRun, error) {
	runs := make(map[string]*recreateRun)
	if r.journalPath == "" {
		return runs, nil
	}
	raw, err := os.ReadFile(r.journalPath)
	if errors.Is(err, os.ErrNotExist) {
		return runs, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &runs); err != nil {
		return nil, err
	}
	return runs, nil
}

func (r *Recreator) editJournal(edit func(map[string]*recreateRun)) error {
	if r.journalPath == "" {
		return nil
	}
	r.journalMu.Lock()
	defer r.journalMu.Unlock()
	runs, err := r.readJournal()
	if err != nil {
		return err
	}
	edit(runs)
	if len(runs) == 0 {
		if err := os.Remove(r.journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.MarshalIndent(runs, "", "  ")
	if err != nil {
		return err
	}
	return durableWriteFile(r.journalPath, raw, 0600)
}

func (r *Recreator) journal(run *recreateRun) error {
	return r.editJournal(func(m map[string]*recreateRun) { m[run.Name] = run })
}

func (r *Recreator) journalDone(name string) {
	if err := r.editJournal(func(m map[string]*recreateRun) { delete(m, name) }); err != nil {
		log.Printf("Recreate: %s: journal: %v", name, err)
	}
}

// settled closes a run whose container is in order. The entry stays while
// there are containers left that share its network.
func (r *Recreator) settled(run *recreateRun) {
	if len(run.Dependents) == 0 {
		r.journalDone(run.Name)
		return
	}
	run.Settled = true
	if err := r.journal(run); err != nil {
		log.Printf("Recreate: %s: journal: %v", run.Name, err)
	}
}

// dependentsLeft notes which containers sharing its network still need
// help. With none left, a settled run is over.
func (r *Recreator) dependentsLeft(name string, left map[string]bool) {
	err := r.editJournal(func(m map[string]*recreateRun) {
		run := m[name]
		if run == nil {
			return
		}
		run.Dependents = slices.DeleteFunc(run.Dependents, func(d runDependent) bool { return !left[d.Name] })
		if run.Settled && len(run.Dependents) == 0 {
			delete(m, name)
		}
	})
	if err != nil {
		log.Printf("Recreate: %s: journal: %v", name, err)
	}
}

// ---- small helpers ----

func (r *Recreator) step(name string, s RecreateStep) {
	if r.progress != nil {
		r.progress(name, s)
	}
}

func (r *Recreator) claim(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy[name] {
		return false
	}
	r.busy[name] = true
	return true
}

func (r *Recreator) release(name string) {
	r.mu.Lock()
	delete(r.busy, name)
	r.mu.Unlock()
}

func (r *Recreator) rename(ctx context.Context, id, name string) error {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	return r.docker.ContainerRename(ctx, id, name)
}

// remove deletes a stopped container and leaves its volumes alone.
func (r *Recreator) remove(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	err := r.docker.ContainerRemove(ctx, id, container.RemoveOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// stop uses the container's own stop timeout, or 30 seconds, the same as
// elsewhere in Constat.
func (r *Recreator) stop(ctx context.Context, id string, cfg *container.Config) error {
	wait := stopWait(cfg)
	ctx, cancel := context.WithTimeout(ctx, wait+dockerTimeout)
	defer cancel()
	seconds := int(wait / time.Second)
	if cfg != nil && cfg.StopTimeout != nil {
		seconds = *cfg.StopTimeout
	}
	return r.docker.ContainerStop(ctx, id, container.StopOptions{Timeout: &seconds})
}

func stopWait(cfg *container.Config) time.Duration {
	if cfg != nil && cfg.StopTimeout != nil {
		if *cfg.StopTimeout < 0 { // wait for as long as it takes
			return 30 * time.Minute
		}
		return time.Duration(*cfg.StopTimeout) * time.Second
	}
	return 30 * time.Second
}

func refused(name string, err error) RecreateResult {
	return RecreateResult{Name: name, Outcome: RecreateRefused, Error: err.Error()}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

var ownContainerID = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)

// mountedContainerID reads a container ID from this process's mounts. It is
// normally Constat's own, but with a shared network it is the other
// container's, so it is only a first guess.
func mountedContainerID() string {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	if m := ownContainerID.FindSubmatch(raw); m != nil {
		return string(m[1])
	}
	return ""
}
