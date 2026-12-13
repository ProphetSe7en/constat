package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/system"
)

const (
	// unraidStatusHost is the file in which Unraid notes, per image, the
	// installed and the newest digest. Unraid only changes it when it pulls
	// an image itself, so without this its Docker page keeps saying "update
	// ready" after an update by Constat.
	unraidStatusHost = "/var/lib/docker/unraid-update-status.json"
	unraidStatusPath = "/unraid-update-status.json" // in the helper
	// unraidListHost is where the Docker page keeps what it shows for each
	// container, with an answer worked out from the file above. It is only
	// worked out again when someone checks for updates in Unraid.
	unraidListHost = "/var/local/emhttp/plugins/dynamix.docker.manager/docker.json"
	unraidListPath = "/unraid-docker.json" // in the helper
	// unraidHelper is the container that writes to the file. Constat does
	// not have the file itself, and a container cannot get a new mount.
	unraidHelper = "constat-unraid-status"
	// unraidHelperArg makes the program do the helper's work and stop.
	unraidHelperArg = "note-for-unraid"
)

// isUnraid reports whether the Docker host runs Unraid.
func isUnraid(info system.Info) bool {
	return strings.Contains(info.OperatingSystem, "Unraid") || strings.HasSuffix(info.KernelVersion, "-Unraid")
}

// tellUnraid records on the host that a container has the newest image of
// ref, with a short-lived container made from Constat's own image. It has no
// network and sees nothing but the two files.
func (u *ContainerUpdater) tellUnraid(ctx context.Context, name, ref, digest string) error {
	if digest == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	u.mu.Lock()
	self := u.rec.selfID
	u.mu.Unlock()
	if self == "" {
		return errors.New("this only works when Constat runs in a container")
	}
	me, err := u.docker.ContainerInspect(ctx, self)
	if err != nil {
		return err
	}
	gone := container.RemoveOptions{Force: true, RemoveVolumes: true}
	_ = u.docker.ContainerRemove(ctx, unraidHelper, gone) // left by a crash
	create := func(mounts ...mount.Mount) (container.CreateResponse, error) {
		return u.docker.ContainerCreate(ctx, &container.Config{
			Image:       me.Image,
			User:        "0:0",
			Entrypoint:  []string{"/constat-ui", unraidHelperArg, name, ref, digest},
			Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		}, &container.HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			Mounts:         mounts,
		}, nil, nil, unraidHelper)
	}
	// Mounts, not binds: Docker would make a folder of a missing file.
	status := mount.Mount{Type: mount.TypeBind, Source: unraidStatusHost, Target: unraidStatusPath}
	list := mount.Mount{Type: mount.TypeBind, Source: unraidListHost, Target: unraidListPath}
	c, err := create(status, list)
	if err != nil && strings.Contains(err.Error(), unraidListHost) {
		// Not there until the Docker page has been opened after a boot, and
		// then made from the status.
		c, err = create(status)
	}
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := u.docker.ContainerRemove(ctx, c.ID, gone); err != nil {
			log.Printf("Update: remove %s: %v", unraidHelper, err)
		}
	}()
	done, failed := u.docker.ContainerWait(ctx, c.ID, container.WaitConditionNextExit)
	if err := u.docker.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		return err
	}
	select {
	case err := <-failed:
		return err
	case res := <-done:
		if res.StatusCode != 0 {
			return errors.New(strings.TrimSpace("the helper container failed. " + u.app.fetchLastLogLines(c.ID, 3)))
		}
	}
	return nil
}

// unraidHelperMain is the whole program when it runs as the helper.
func unraidHelperMain(args []string) int {
	if len(args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: constat-ui "+unraidHelperArg+" <container> <image> <digest>")
		return 2
	}
	err := noteForUnraid(unraidStatusPath, args[1], args[2])
	if _, missing := os.Stat(unraidListPath); err == nil && missing == nil {
		err = noteInUnraidList(unraidListPath, args[0])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// noteForUnraid records in the file that the newest image of ref is installed.
func noteForUnraid(path, ref, digest string) error {
	return changeUnraidFile(path, func(images map[string]json.RawMessage) error {
		entry, err := json.Marshal(map[string]string{"local": digest, "remote": digest, "status": "true"})
		images[unraidImageKey(ref)] = entry
		return err
	})
}

// noteInUnraidList marks a container as up to date on the Docker page. One
// that is not listed, or that Unraid shows no status for, is left alone.
func noteInUnraidList(path, name string) error {
	return changeUnraidFile(path, func(list map[string]json.RawMessage) error {
		var entry map[string]json.RawMessage
		if len(list[name]) == 0 {
			return nil
		}
		if err := json.Unmarshal(list[name], &entry); err != nil {
			return fmt.Errorf("not in the format Unraid uses: %w", err)
		}
		if was := string(entry["updated"]); was != `"false"` && was != `"NULL"` {
			return nil
		}
		entry["updated"] = json.RawMessage(`"true"`)
		raw, err := json.Marshal(entry)
		list[name] = raw
		return err
	})
}

// changeUnraidFile changes one of Unraid's files, a list by name.
func changeUnraidFile(path string, change func(map[string]json.RawMessage) error) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New(path + " is a folder, not a file")
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed path
	if err != nil {
		return err
	}
	entries := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &entries); err != nil {
		// Unraid writes an empty list as [].
		var none []any
		if len(raw) > 0 && (json.Unmarshal(raw, &none) != nil || len(none) > 0) {
			return fmt.Errorf("not in the format Unraid uses: %w", err)
		}
	}
	if entries == nil {
		entries = make(map[string]json.RawMessage)
	}
	if err := change(entries); err != nil {
		return err
	}
	out, err := json.MarshalIndent(entries, "", "    ")
	if err != nil {
		return err
	}
	// Written in place, as Unraid does. A single mounted file cannot be
	// replaced by another one.
	f, err := os.OpenFile(path, os.O_WRONLY, 0) // #nosec G304 -- fixed path
	if err != nil {
		return err
	}
	_, err = f.WriteAt(out, 0)
	if err == nil {
		err = f.Truncate(int64(len(out)))
	}
	return errors.Join(err, f.Close())
}

// unraidImageKey writes an image name the way Unraid does: as it was given,
// with library/ in front of a bare name and :latest where there is no tag.
func unraidImageKey(ref string) string {
	if !strings.Contains(ref, "/") {
		ref = "library/" + ref
	}
	if !strings.Contains(ref[strings.LastIndex(ref, "/"):], ":") {
		ref += ":latest"
	}
	return ref
}
