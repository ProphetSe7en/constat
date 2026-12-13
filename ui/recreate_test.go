package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// ---- settings carried over ----

const testOldID = "aaaaaaaaaaaa1111111111111111111111111111111111111111111111111111"

func testInspect() container.InspectResponse {
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID: testOldID, Name: "/app", Image: "sha256:old",
			State:      &container.State{Running: true, Status: "running"},
			HostConfig: &container.HostConfig{NetworkMode: "web"},
		},
		Config: &container.Config{
			Image:      "example/app:latest",
			Hostname:   testOldID[:12],
			Env:        []string{"PATH=/old", "MINE=1", "VERSION=1"},
			Labels:     map[string]string{"version": "1", "mine": "yes", "net.unraid.docker.managed": "dockerman"},
			Entrypoint: []string{"/init"},
			Cmd:        []string{"serve"},
			WorkingDir: "/app",
			Healthcheck: &container.HealthConfig{
				Test: []string{"CMD", "old-check"}, Interval: 5 * time.Second, Retries: 3,
			},
		},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"web": {NetworkID: "n1", MacAddress: "d6:00:00:00:00:01", IPAddress: "172.18.0.5", Aliases: []string{"www", testOldID[:12]},
				IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: "172.18.0.50"}},
			"db": {NetworkID: "n2", MacAddress: "d6:00:00:00:00:02", IPAddress: "172.19.0.9"},
		}},
	}
}

func testOldImage() *image.InspectResponse {
	ic := &dockerspec.DockerOCIImageConfig{}
	ic.Env = []string{"PATH=/old", "VERSION=1"}
	ic.Labels = map[string]string{"version": "1"}
	ic.Entrypoint = []string{"/init"}
	ic.Cmd = []string{"serve"}
	ic.WorkingDir = "/app"
	ic.Healthcheck = &dockerspec.HealthcheckConfig{Test: []string{"CMD", "old-check"}, Interval: 30 * time.Second, Retries: 3}
	return &image.InspectResponse{ID: "sha256:old", Config: ic}
}

func TestSpecImageDefaultsFollowTheNewImage(t *testing.T) {
	s, err := specFromInspect(testInspect(), "example/app:latest", "sha256:new", testOldImage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.config.Env, []string{"MINE=1"}) {
		t.Errorf("env = %v", s.config.Env)
	}
	if _, ok := s.config.Labels["version"]; ok || s.config.Labels["mine"] != "yes" || s.config.Labels["net.unraid.docker.managed"] == "" {
		t.Errorf("labels = %v", s.config.Labels)
	}
	if s.config.Entrypoint != nil || s.config.Cmd != nil || s.config.WorkingDir != "" {
		t.Errorf("entrypoint %v cmd %v dir %q", s.config.Entrypoint, s.config.Cmd, s.config.WorkingDir)
	}
	want := container.HealthConfig{Interval: 5 * time.Second}
	if s.config.Healthcheck == nil || !reflect.DeepEqual(*s.config.Healthcheck, want) {
		t.Errorf("only the user's own interval should remain, got %+v", s.config.Healthcheck)
	}
}

func TestSpecCustomEntrypointKeepsItsCommand(t *testing.T) {
	in := testInspect()
	in.Config.Entrypoint = []string{"/mine"}
	s, err := specFromInspect(in, "example/app:latest", "sha256:new", testOldImage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !sameStrings(s.config.Entrypoint, []string{"/mine"}) || !sameStrings(s.config.Cmd, []string{"serve"}) {
		t.Errorf("entrypoint %v cmd %v", s.config.Entrypoint, s.config.Cmd)
	}
}

func TestSpecSameImageKeepsEverything(t *testing.T) {
	in := testInspect()
	s, err := specFromInspect(in, in.Config.Image, in.Image, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.config.Env, in.Config.Env) || !reflect.DeepEqual(s.config.Labels, in.Config.Labels) {
		t.Errorf("env %v labels %v", s.config.Env, s.config.Labels)
	}
	s.config.Labels["x"] = "y"
	if _, leaked := in.Config.Labels["x"]; leaked {
		t.Error("the spec shares memory with the inspect data")
	}
}

func TestSpecChangedImageNeedsTheOldOne(t *testing.T) {
	if _, err := specFromInspect(testInspect(), "example/app:latest", "sha256:new", nil, nil); err == nil {
		t.Error("must refuse when the old image's defaults are unknown")
	}
}

func TestSpecNetworks(t *testing.T) {
	in := testInspect()
	s, err := specFromInspect(in, "x", in.Image, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.config.Hostname != "" {
		t.Errorf("the generated hostname must not be carried over: %q", s.config.Hostname)
	}
	web := s.primary.EndpointsConfig["web"]
	if web == nil || web.IPAMConfig == nil || web.IPAMConfig.IPv4Address != "172.18.0.50" {
		t.Fatalf("fixed address lost: %+v", web)
	}
	if !reflect.DeepEqual(web.Aliases, []string{"www"}) || web.IPAddress != "" || web.MacAddress != "" {
		t.Errorf("endpoint = %+v", web)
	}
	if db := s.extra["db"]; db == nil || db.IPAddress != "" || db.MacAddress != "" || len(s.extra) != 1 {
		t.Errorf("extra = %+v", s.extra)
	}

	in.Config.MacAddress = "02:11:22:33:44:55"
	s, _ = specFromInspect(in, "x", in.Image, nil, nil)
	if got := s.primary.EndpointsConfig["web"].MacAddress; got != "02:11:22:33:44:55" {
		t.Errorf("chosen MAC address lost: %q", got)
	}

	delete(in.NetworkSettings.Networks, "web")
	s, _ = specFromInspect(in, "x", in.Image, nil, nil)
	if s.dropPrimary != "web" || s.primary != nil {
		t.Errorf("a network the container has left must be left again: %+v", s)
	}
}

func TestSpecSharedNetwork(t *testing.T) {
	in := testInspect()
	in.HostConfig.NetworkMode = "container:oldparent"
	in.HostConfig.PortBindings = nat.PortMap{"80/tcp": {{HostPort: "80"}}}
	in.Config.ExposedPorts = nat.PortSet{"80/tcp": {}}
	in.Config.Hostname = "parenthost"
	s, err := specFromInspect(in, "x", in.Image, nil, map[string]string{"oldparent": "newparent"})
	if err != nil {
		t.Fatal(err)
	}
	if s.host.NetworkMode != "container:newparent" {
		t.Errorf("network mode = %s", s.host.NetworkMode)
	}
	if s.config.Hostname != "" || s.config.ExposedPorts != nil || s.host.PortBindings != nil || s.primary != nil || s.extra != nil {
		t.Errorf("settings Docker refuses with a shared network: %+v %+v", s.config, s.host)
	}
}

func TestSpecVolumes(t *testing.T) {
	in := testInspect()
	in.HostConfig.Binds = []string{"/host/config:/config:rw", "named:/named"}
	in.HostConfig.Mounts = []mount.Mount{{Type: mount.TypeVolume, Target: "/anonmount"}}
	in.Config.Volumes = map[string]struct{}{"/data": {}, "/config": {}}
	in.Mounts = []container.MountPoint{
		{Type: mount.TypeBind, Source: "/host/config", Destination: "/config", RW: true},
		{Type: mount.TypeVolume, Name: "named", Destination: "/named", RW: true},
		{Type: mount.TypeVolume, Name: "hash1", Destination: "/data", RW: true},
		{Type: mount.TypeVolume, Name: "hash2", Destination: "/anonmount", RW: true},
	}
	s, err := specFromInspect(in, "x", in.Image, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/host/config:/config:rw", "named:/named", "hash1:/data"}; !reflect.DeepEqual(s.host.Binds, want) {
		t.Errorf("binds = %v", s.host.Binds)
	}
	if s.host.Mounts[0].Source != "hash2" {
		t.Errorf("mounts = %+v", s.host.Mounts)
	}
}

func TestComposeLabelFollowsTheImage(t *testing.T) {
	amd := &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	manifest := func(id, arch string) image.ManifestSummary {
		return image.ManifestSummary{ID: id, Kind: image.ManifestKindImage, Available: true,
			ImageData: &image.ImageProperties{Platform: ocispec.Platform{OS: "linux", Architecture: arch}}}
	}
	f := newFake()
	f.manifests = []image.ManifestSummary{manifest("sha256:arm", "arm64"), manifest("sha256:amd", "amd64")}
	for name, c := range map[string]struct {
		note string
		cur  *ocispec.Descriptor
		want string
	}{
		"not made by compose": {"", nil, ""},
		"image ID":            {"sha256:old", nil, "sha256:new"},
		"platform manifest":   {"sha256:m1", &ocispec.Descriptor{Digest: "sha256:m1", Platform: amd}, "sha256:amd"},
	} {
		in := testInspect()
		in.ImageManifestDescriptor = c.cur
		if c.note != "" {
			in.Config.Labels[composeImageLabel] = c.note
		}
		s, err := specFromInspect(in, "x", "sha256:new", testOldImage(), nil)
		if err != nil {
			t.Fatal(err)
		}
		fastRecreator(f, "").updateComposeLabel(context.Background(), in, s, "sha256:new")
		if got := s.config.Labels[composeImageLabel]; got != c.want {
			t.Errorf("%s: label = %q, want %q", name, got, c.want)
		}
	}
}

func TestCreateLinks(t *testing.T) {
	if got := createLinks([]string{"/db:/app/database"}); !reflect.DeepEqual(got, []string{"db:database"}) {
		t.Errorf("links = %v", got)
	}
}

func TestCheckPullable(t *testing.T) {
	id := "sha256:abcdef123456" + strings.Repeat("0", 52)
	for ref, ok := range map[string]bool{
		"ghcr.io/me/app:latest": true, "alpine": true, "decade": true,
		"alpine@sha256:abc": false, id: false, "abcdef123456": false,
	} {
		if err := checkPullable(ref, id); (err == nil) != ok {
			t.Errorf("%s: %v", ref, err)
		}
	}
}

// ---- the swap itself, against a small stand-in for Docker ----

type fakeBox struct {
	id, name, image, mode string
	running, created      bool
	health                string
	removed               bool
	startedNo             int
}

type fakeDocker struct {
	boxes     []*fakeBox
	tags      map[string]string // image name -> ID
	next      string            // ID a pull brings in
	manifests []image.ManifestSummary
	newHealth string
	newExits  bool

	calls   int
	failAt  int // this changing call fails without taking effect
	lostAt  int // this one takes effect, but the answer is an error
	crashAt int // from here on nothing works any more
	log     []string
	// journal is put aside at the crash, because the code under test goes on.
	journal string
}

func (f *fakeDocker) saveJournal() {
	if f.journal == "" || f.calls != f.crashAt {
		return
	}
	if raw, err := os.ReadFile(f.journal); err == nil {
		_ = os.WriteFile(f.journal+".crash", raw, 0600)
	}
}

var errInjected = errors.New("injected")

func (f *fakeDocker) do(what string, effect func() error) error {
	f.calls++
	f.log = append(f.log, what)
	if f.crashAt > 0 && f.calls >= f.crashAt {
		f.saveJournal()
		return errInjected
	}
	if f.calls == f.failAt {
		return errInjected
	}
	err := effect()
	if err == nil && f.calls == f.lostAt {
		return errInjected
	}
	return err
}

func (f *fakeDocker) find(ref string) *fakeBox {
	for _, b := range f.boxes {
		if !b.removed && (b.id == ref || b.name == ref) {
			return b
		}
	}
	return nil
}

func notFound(what string) error { return fmt.Errorf("%s: %w", what, errdefs.ErrNotFound) }

func (f *fakeDocker) ContainerInspect(_ context.Context, ref string) (container.InspectResponse, error) {
	if f.crashAt > 0 && f.calls >= f.crashAt {
		return container.InspectResponse{}, errInjected
	}
	b := f.find(ref)
	if b == nil {
		return container.InspectResponse{}, notFound(ref)
	}
	st := &container.State{Running: b.running, Status: "exited"}
	if b.running {
		st.Status = "running"
	} else if b.created {
		st.Status = "created"
	}
	st.StartedAt = time.Unix(int64(b.startedNo), 0).UTC().Format(time.RFC3339Nano)
	if b.health != "" {
		st.Health = &container.Health{Status: b.health}
	}
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: b.id, Name: "/" + b.name, Image: b.image, State: st,
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(b.mode)}},
		Config:          &container.Config{Image: "app:latest"},
		NetworkSettings: &container.NetworkSettings{},
	}, nil
}

func (f *fakeDocker) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	var out []container.Summary
	for _, b := range f.boxes {
		if !b.removed {
			out = append(out, container.Summary{ID: b.id, Names: []string{"/" + b.name}})
		}
	}
	return out, nil
}

func (f *fakeDocker) ContainerCreate(_ context.Context, cfg *container.Config, host *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, name string) (container.CreateResponse, error) {
	id := fmt.Sprintf("new%d", len(f.boxes))
	err := f.do("create "+name, func() error {
		if f.find(name) != nil {
			return errors.New("name in use")
		}
		f.boxes = append(f.boxes, &fakeBox{id: id, name: name, image: f.tags[cfg.Image], mode: string(host.NetworkMode), created: true})
		return nil
	})
	if err != nil {
		return container.CreateResponse{}, err
	}
	return container.CreateResponse{ID: id}, nil
}

func (f *fakeDocker) ContainerRename(_ context.Context, id, name string) error {
	return f.do("rename "+id+" "+name, func() error {
		if f.find(name) != nil {
			return errors.New("name in use")
		}
		f.find(id).name = name
		return nil
	})
}

func (f *fakeDocker) ContainerStart(_ context.Context, id string, _ container.StartOptions) error {
	return f.do("start "+id, func() error {
		b := f.find(id)
		for _, o := range f.boxes {
			if o != b && !o.removed && o.running && strings.HasPrefix(o.name, "app") && strings.HasPrefix(b.name, "app") {
				return errors.New("port in use")
			}
		}
		if to, ok := strings.CutPrefix(b.mode, "container:"); ok {
			if p := f.find(to); p == nil || !p.running {
				return errors.New("cannot join the network of a container that is not running")
			}
		}
		b.running, b.created, b.startedNo = true, false, f.calls
		if strings.HasPrefix(id, "new") {
			b.health = f.newHealth
			b.running = !f.newExits
		}
		return nil
	})
}

func (f *fakeDocker) ContainerStop(_ context.Context, id string, _ container.StopOptions) error {
	return f.do("stop "+id, func() error { f.find(id).running = false; return nil })
}

func (f *fakeDocker) ContainerRestart(_ context.Context, id string, _ container.StopOptions) error {
	return f.do("restart "+id, func() error { b := f.find(id); b.running, b.startedNo = true, f.calls; return nil })
}

func (f *fakeDocker) ContainerRemove(_ context.Context, id string, o container.RemoveOptions) error {
	return f.do("remove "+id, func() error {
		b := f.find(id)
		if b == nil {
			return notFound(id)
		}
		if b.running || o.RemoveVolumes || o.Force {
			return errors.New("must only remove stopped containers, and never their volumes")
		}
		b.removed = true
		return nil
	})
}

func (f *fakeDocker) NetworkConnect(context.Context, string, string, *network.EndpointSettings) error {
	return f.do("connect", func() error { return nil })
}
func (f *fakeDocker) NetworkDisconnect(context.Context, string, string, bool) error {
	return f.do("disconnect", func() error { return nil })
}

func (f *fakeDocker) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	if strings.HasPrefix(ref, "sha256:") {
		return image.InspectResponse{ID: ref, Manifests: f.manifests}, nil
	}
	if id, ok := f.tags[ref]; ok {
		return image.InspectResponse{ID: id}, nil
	}
	return image.InspectResponse{}, notFound(ref)
}

func (f *fakeDocker) ImagePull(_ context.Context, ref string, _ image.PullOptions) (io.ReadCloser, error) {
	if f.next == "bad" {
		return io.NopCloser(strings.NewReader(`{"status":"Pulling"}{"error":"disk full"}`)), nil
	}
	if f.next != "" {
		f.tags[ref] = f.next
	}
	return io.NopCloser(strings.NewReader(`{"status":"done"}`)), nil
}

func (f *fakeDocker) ImageTag(_ context.Context, source, target string) error {
	f.tags[target] = source
	return nil
}

func newFake() *fakeDocker {
	return &fakeDocker{
		boxes: []*fakeBox{{id: "old", name: "app", image: "sha256:1", mode: "none", running: true, health: "healthy"}},
		tags:  map[string]string{"app:latest": "sha256:1"}, next: "sha256:2", newHealth: "healthy",
	}
}

func fastRecreator(f *fakeDocker, journal string) *Recreator {
	r := NewRecreator(f)
	r.stableFor, r.unhealthyGrace, r.poll = 5*time.Millisecond, 5*time.Millisecond, time.Millisecond
	r.journalPath = journal
	return r
}

// assertSettled checks what must hold after every run, however it went:
// one working container under the real name and nothing left behind.
func assertSettled(t *testing.T, f *fakeDocker, wantID string) {
	t.Helper()
	var left []string
	for _, b := range f.boxes {
		if !b.removed {
			left = append(left, b.name+"="+b.id)
		}
	}
	b := f.find("app")
	if b == nil || !b.running || (wantID != "" && b.id != wantID) || len(left) != 1 {
		t.Errorf("containers = %v, want only a running app (%s). calls: %s", left, wantID, strings.Join(f.log, ", "))
	}
}

func TestRecreateUpdatesImage(t *testing.T) {
	f := newFake()
	res := fastRecreator(f, filepath.Join(t.TempDir(), "j")).Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
	if res.Outcome != RecreateDone || res.OldImageID != "sha256:1" || res.NewImageID != "sha256:2" {
		t.Fatalf("%+v", res)
	}
	assertSettled(t, f, "new1")
	if i, j := strings.Index(strings.Join(f.log, ","), "create app"), strings.Index(strings.Join(f.log, ","), "stop old"); i < 0 || j < i {
		t.Errorf("the new container must exist before the old one stops: %v", f.log)
	}
}

func TestRecreateNothingNewer(t *testing.T) {
	f := newFake()
	f.next = ""
	if res := fastRecreator(f, "").Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true}); res.Outcome != RecreateUnchanged || f.calls != 0 {
		t.Errorf("%+v, calls %v", res, f.log)
	}
}

func TestRecreatePullErrorInStream(t *testing.T) {
	f := newFake()
	f.next = "bad"
	res := fastRecreator(f, "").Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
	if res.Outcome != RecreateRefused || !strings.Contains(res.Error, "disk full") || f.calls != 0 {
		t.Errorf("%+v, calls %v", res, f.log)
	}
}

func TestRecreateBadImageRollsBack(t *testing.T) {
	for name, breakIt := range map[string]func(*fakeDocker){
		"unhealthy": func(f *fakeDocker) { f.newHealth = "unhealthy" },
		"exits":     func(f *fakeDocker) { f.newExits = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			breakIt(f)
			res := fastRecreator(f, "").Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
			if res.Outcome != RecreateRolledBack || !res.Interrupted || res.Error == "" {
				t.Fatalf("%+v", res)
			}
			assertSettled(t, f, "old")
			if f.tags["app:latest"] != "sha256:1" {
				t.Errorf("the image name still points at the bad image")
			}
			if !strings.Contains(strings.Join(f.log, ","), "rename new1 app"+failedSuffix) {
				t.Errorf("the failed container was deleted under the real name, which wipes its statistics: %v", f.log)
			}
		})
	}
}

func TestRecreateStoppedStaysStopped(t *testing.T) {
	f := newFake()
	f.boxes[0].running = false
	res := fastRecreator(f, "").Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
	if b := f.find("app"); res.Outcome != RecreateDone || !res.Stopped || b == nil || b.running || b.id != "new1" {
		t.Errorf("%+v %+v", res, f.find("app"))
	}
}

// Every call that changes something fails once, before or after taking
// effect, in a good update and in the rollback of a bad one. A container
// must be running under the real name afterwards, or the result must say
// that it needs a person. The next attempt must put everything right.
func TestRecreateAnyCallFails(t *testing.T) {
	for _, health := range []string{"healthy", "unhealthy"} {
		clean := newFake()
		clean.newHealth = health
		fastRecreator(clean, "").Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
		for _, lost := range []bool{false, true} {
			for n := 1; n <= clean.calls; n++ {
				t.Run(fmt.Sprintf("%s/lost=%v/%s", health, lost, clean.log[n-1]), func(t *testing.T) {
					f := newFake()
					f.newHealth = health
					if lost {
						f.lostAt = n
					} else {
						f.failAt = n
					}
					r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
					res := r.Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
					b := f.find("app")
					if res.Outcome != RecreateFailed && (b == nil || !b.running) {
						t.Errorf("claims %s, but app is not running: %v", res.Outcome, f.log)
					}
					if health == "healthy" && res.Outcome == RecreateFailed {
						t.Errorf("one failed call must not cost the container: %+v", res)
					}

					f.newHealth = "healthy"
					res = r.Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
					if res.Outcome != RecreateDone && res.Outcome != RecreateUnchanged {
						t.Errorf("second attempt: %+v, calls %v", res, f.log)
					}
					assertSettled(t, f, "")
				})
			}
		}
	}
}

// Constat disappears at every possible moment, both during a good update
// and during the rollback of a bad one. After a restart, Recover must leave
// one running container.
func TestRecoverAfterCrashAnywhere(t *testing.T) {
	for _, health := range []string{"healthy", "unhealthy"} {
		clean := newFake()
		clean.newHealth = health
		fastRecreator(clean, "").Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})
		for n := 1; n <= clean.calls; n++ {
			t.Run(health+"/"+clean.log[n-1], func(t *testing.T) {
				f := newFake()
				f.newHealth = health
				f.crashAt = n
				j := filepath.Join(t.TempDir(), "j")
				f.journal = j
				fastRecreator(f, j).Recreate(context.Background(), RecreateRequest{Name: "app", Pull: true})

				f.crashAt, j = 0, j+".crash"
				r := fastRecreator(f, j)
				r.Recover(context.Background())
				assertSettled(t, f, "")
				if runs, err := r.readJournal(); err != nil || len(runs) != 0 {
					t.Errorf("journal not empty: %v %v", runs, err)
				}
			})
		}
	}
}

func TestRecoverLeavesOtherPeoplesContainerAlone(t *testing.T) {
	f := newFake()
	j := filepath.Join(t.TempDir(), "j")
	r := fastRecreator(f, j)
	if err := r.journal(&recreateRun{Name: "app", OldID: "old", WasRunning: true}); err != nil {
		t.Fatal(err)
	}
	f.boxes[0].name, f.boxes[0].running = "app"+backupSuffix, false
	f.boxes = append(f.boxes, &fakeBox{id: "theirs", name: "app", running: true})
	r.Recover(context.Background())
	if f.calls != 0 {
		t.Errorf("touched something: %v", f.log)
	}
}

func TestRecreateDependents(t *testing.T) {
	setup := func() *fakeDocker {
		f := newFake()
		f.boxes = append(f.boxes,
			&fakeBox{id: "c1", name: "child", image: "sha256:1", mode: "container:old", running: true, health: "healthy"},
			&fakeBox{id: "c2", name: "asleep", image: "sha256:1", mode: "container:old"},
			&fakeBox{id: "c3", name: "unrelated", image: "sha256:1", mode: "none", running: true})
		return f
	}
	t.Run("moved to the new container", func(t *testing.T) {
		f := setup()
		res := fastRecreator(f, "").RecreateWithDependents(context.Background(), RecreateRequest{Name: "app", Pull: true})
		if res.Outcome != RecreateDone || len(res.Dependents) != 2 {
			t.Fatalf("%+v", res)
		}
		want := "container:" + res.NewID
		if c := f.find("child"); c == nil || c.mode != want || !c.running {
			t.Errorf("child = %+v", c)
		}
		if c := f.find("asleep"); c == nil || c.mode != want || c.running {
			t.Errorf("asleep = %+v", c)
		}
		if c := f.find("unrelated"); c.id != "c3" {
			t.Errorf("unrelated was touched")
		}
	})
	t.Run("restarted after a rollback", func(t *testing.T) {
		f := setup()
		f.newHealth = "unhealthy"
		res := fastRecreator(f, "").RecreateWithDependents(context.Background(), RecreateRequest{Name: "app", Pull: true})
		if res.Outcome != RecreateRolledBack || len(res.Dependents) != 1 || f.log[len(f.log)-1] != "restart c1" {
			t.Errorf("%+v, calls %v", res, f.log)
		}
	})
	t.Run("refused when Constat is one of them", func(t *testing.T) {
		f := setup()
		r := fastRecreator(f, "")
		r.selfID = "c1"
		if res := r.RecreateWithDependents(context.Background(), RecreateRequest{Name: "app"}); res.Outcome != RecreateRefused || f.calls != 0 {
			t.Errorf("%+v, calls %v", res, f.log)
		}
	})
}

// The same crash test for a container others share a network with. Each
// dependent that ran must run again, inside the network that exists now,
// also when the whole server went down.
func TestRecoverDependentsAfterCrashAnywhere(t *testing.T) {
	setup := func(health string) *fakeDocker {
		f := newFake()
		f.newHealth = health
		f.boxes = append(f.boxes,
			&fakeBox{id: "c1", name: "child", image: "sha256:1", mode: "container:old", running: true, health: "healthy"},
			&fakeBox{id: "c2", name: "asleep", image: "sha256:1", mode: "container:old"})
		return f
	}
	req := RecreateRequest{Name: "app", Pull: true}
	for _, health := range []string{"healthy", "unhealthy"} {
		clean := setup(health)
		fastRecreator(clean, "").RecreateWithDependents(context.Background(), req)
		for _, reboot := range []bool{false, true} {
			for n := 1; n <= clean.calls; n++ {
				t.Run(fmt.Sprintf("%s/reboot=%v/%s", health, reboot, clean.log[n-1]), func(t *testing.T) {
					f := setup(health)
					f.crashAt = n
					j := filepath.Join(t.TempDir(), "j")
					f.journal = j
					fastRecreator(f, j).RecreateWithDependents(context.Background(), req)
					f.crashAt, j = 0, j+".crash"
					if reboot {
						for _, b := range f.boxes {
							b.running = false
						}
					}
					r := fastRecreator(f, j)
					r.Recover(context.Background())

					app := f.find("app")
					if app == nil || !app.running {
						t.Fatalf("app = %+v, calls %v", app, f.log)
					}
					for name, running := range map[string]bool{"child": true, "asleep": false} {
						b := f.find(name)
						if b == nil || b.running != running || b.mode != "container:"+app.id {
							t.Errorf("%s = %+v, app is %s, calls %v", name, b, app.id, f.log)
						} else if running && b.startedNo < app.startedNo {
							t.Errorf("%s is still in the old network, calls %v", name, f.log)
						}
					}
					left := 0
					for _, b := range f.boxes {
						if !b.removed {
							left++
						}
					}
					if runs, err := r.readJournal(); left != 3 || err != nil || len(runs) != 0 {
						t.Errorf("%d containers left, journal %v %v, calls %v", left, runs, err, f.log)
					}
				})
			}
		}
	}
}

// Moved to a new network, the old container has nowhere to go back to. A
// new one that is slow to get healthy is kept.
func TestRecreateDependentIsNotRolledBack(t *testing.T) {
	f := newFake()
	f.boxes[0].id = "new0"
	f.boxes = append(f.boxes, &fakeBox{id: "c1", name: "child", image: "sha256:1", mode: "container:gone", running: true, health: "healthy"})
	f.newHealth = "unhealthy"
	r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
	r.logs = func(string) string { return "last words" }
	res := r.RecreateWithDependents(context.Background(), RecreateRequest{Name: "child", Repoint: map[string]string{"gone": "new0"}})
	if b := f.find("child"); res.Outcome != RecreateDone || res.Warning == "" || res.Log != "last words" || b == nil || !b.running || b.mode != "container:new0" {
		t.Errorf("%+v, child = %+v", res, f.find("child"))
	}
}

func TestRecreateRefusals(t *testing.T) {
	f := newFake()
	r := fastRecreator(f, "")
	r.selfID = "old"
	if res := r.Recreate(context.Background(), RecreateRequest{Name: "app"}); res.Outcome != RecreateRefused {
		t.Errorf("own container: %+v", res)
	}
	r.selfID = ""
	r.busy["app"] = true
	if res := r.Recreate(context.Background(), RecreateRequest{Name: "app"}); res.Outcome != RecreateRefused {
		t.Errorf("busy: %+v", res)
	}
	r.release("app")
	f.boxes = append(f.boxes, &fakeBox{id: "left", name: "app" + backupSuffix})
	if res := r.Recreate(context.Background(), RecreateRequest{Name: "app"}); res.Outcome != RecreateRefused {
		t.Errorf("leftover: %+v", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.boxes = f.boxes[:1]
	if res := r.Recreate(ctx, RecreateRequest{Name: "app"}); res.Outcome != RecreateRefused || f.calls != 0 {
		t.Errorf("cancelled before start: %+v %v", res, f.log)
	}
}

// ---- things that change while the image downloads ----

func TestRecreateGoesByTheStateRightBeforeTheSwap(t *testing.T) {
	for _, now := range []bool{true, false} {
		f := newFake()
		f.boxes[0].running = !now
		r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
		r.begin = func(context.Context) error {
			r.begin = nil // it is called for each container
			f.boxes[0].running = now
			f.boxes = append(f.boxes, &fakeBox{id: "c1", name: "late", image: "sha256:1", mode: "container:old", running: now, health: "healthy"})
			return nil
		}
		res := r.RecreateWithDependents(context.Background(), RecreateRequest{Name: "app", Pull: true})
		app, late := f.find("app"), f.find("late")
		if res.Outcome != RecreateDone || app.id == "old" || app.running != now || f.find("app"+backupSuffix) != nil {
			t.Errorf("running=%v: %+v, app = %+v, calls %v", now, res, app, f.log)
		}
		if late.mode != "container:"+app.id || late.running != now {
			t.Errorf("running=%v: a container that came along during the download = %+v", now, late)
		}
	}
}

func TestRecreateStopsIfTheContainerWasReplacedMeanwhile(t *testing.T) {
	f := newFake()
	r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
	r.begin = func(context.Context) error { f.boxes[0].id = "other"; return nil }
	res := r.RecreateWithDependents(context.Background(), RecreateRequest{Name: "app", Pull: true})
	if res.Outcome != RecreateRefused || f.calls != 0 || f.tags["app:latest"] != "sha256:1" {
		t.Errorf("%+v, calls %v, tags %v", res, f.log, f.tags)
	}
}

// ---- containers that share the network ----

func TestDependentThatStoppedDuringTheSwapIsStarted(t *testing.T) {
	f := newFake()
	f.boxes = append(f.boxes, &fakeBox{id: "c1", name: "child", image: "sha256:1", mode: "container:old", running: true, health: "healthy"})
	r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
	r.progress = func(name string, s RecreateStep) {
		if name == "app" && s == StepVerify {
			f.find("child").running = false // it gave up without a network
		}
	}
	res := r.RecreateWithDependents(context.Background(), RecreateRequest{Name: "app", Pull: true})
	if b := f.find("child"); res.Outcome != RecreateDone || !b.running || b.mode != "container:"+f.find("app").id {
		t.Errorf("%+v, child = %+v", res, b)
	}
}

func TestDependentsAreCheckedBeforeAnythingIsTouched(t *testing.T) {
	f := newFake()
	f.boxes = append(f.boxes,
		&fakeBox{id: "c1", name: "child", image: "sha256:1", mode: "container:old", running: true},
		&fakeBox{id: "x", name: "child" + backupSuffix, image: "sha256:1", mode: "none"})
	r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
	req := RecreateRequest{Name: "app", Pull: true}
	if res := r.RecreateWithDependents(context.Background(), req); res.Outcome != RecreateRefused || f.calls != 0 || !strings.Contains(res.Error, "child") {
		t.Errorf("%+v, calls %v", res, f.log)
	}

	// Something else moves them: only Constat's own network matters then.
	req.LeaveDependents = true
	r.selfID = "c1"
	if res := r.RecreateWithDependents(context.Background(), req); res.Outcome != RecreateRefused || f.calls != 0 {
		t.Errorf("Constat's own network: %+v, calls %v", res, f.log)
	}
	r.selfID = ""
	if res := r.RecreateWithDependents(context.Background(), req); res.Outcome != RecreateDone {
		t.Errorf("left to another program: %+v", res)
	}
}

func TestRecoverKeepsTryingForDependents(t *testing.T) {
	f := newFake()
	f.boxes[0].id, f.boxes[0].running = "new0", false // the server has just booted
	f.boxes = append(f.boxes, &fakeBox{id: "c1", name: "child", image: "sha256:1", mode: "container:old"})
	r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
	if err := r.journal(&recreateRun{Name: "app", OldID: "old", NewID: "new0", WasRunning: true, Settled: true,
		Dependents: []runDependent{{Name: "child", Running: true}}}); err != nil {
		t.Fatal(err)
	}
	f.failAt = 1 // starting app does not work yet
	if out := r.Recover(context.Background()); len(out) != 1 || out[0].Outcome != RecreateFailed {
		t.Fatalf("first try: %+v", out)
	}
	if names, err := r.Interrupted(); err != nil || !reflect.DeepEqual(names, []string{"app", "child"}) {
		t.Fatalf("forgotten after the first try: %v %v", names, err)
	}
	if out := r.Recover(context.Background()); len(out) != 1 || out[0].Outcome != RecreateDone {
		t.Errorf("second try: %+v", out)
	}
	if b := f.find("child"); !b.running || b.mode != "container:new0" {
		t.Errorf("child = %+v", b)
	}
	if names, _ := r.Interrupted(); len(names) != 0 {
		t.Errorf("still in the journal: %v", names)
	}
}

// ---- recovery ----

func TestRecoverDamagedJournal(t *testing.T) {
	for name, withNew := range map[string]bool{"only the old one": false, "both exist": true} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			f.boxes[0].name, f.boxes[0].running = "app"+backupSuffix, false
			if withNew {
				f.boxes = append(f.boxes, &fakeBox{id: "new1", name: "app", image: "sha256:2", mode: "none", running: true})
			}
			j := filepath.Join(t.TempDir(), "j")
			if err := os.WriteFile(j, nil, 0600); err != nil {
				t.Fatal(err)
			}
			r := fastRecreator(f, j)
			if _, err := r.Interrupted(); err == nil {
				t.Error("a damaged journal must not look like an empty one")
			}
			out := r.Recover(context.Background())
			if withNew {
				if len(out) != 1 || out[0].Outcome != RecreateFailed || f.calls != 0 {
					t.Errorf("a person has to choose: %+v, calls %v", out, f.log)
				}
			} else {
				assertSettled(t, f, "old")
			}
			if _, err := r.Interrupted(); err != nil {
				t.Errorf("later updates are still blocked: %v", err)
			}
		})
	}
}

func TestRecoverWhenDockerStartedBoth(t *testing.T) {
	f := newFake()
	f.boxes[0].name = "app" + backupSuffix
	f.boxes = append(f.boxes, &fakeBox{id: "new1", name: "app", image: "sha256:2", mode: "none", running: true, health: "healthy"})
	r := fastRecreator(f, filepath.Join(t.TempDir(), "j"))
	if err := r.journal(&recreateRun{Name: "app", OldID: "old", NewID: "new1", WasRunning: true, WasHealthy: true}); err != nil {
		t.Fatal(err)
	}
	r.Recover(context.Background())
	assertSettled(t, f, "new1")
}
