package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

func TestUpdateMessage(t *testing.T) {
	for name, c := range map[string]struct {
		res   RecreateResult
		title string
		want  []string
		ok    bool
	}{
		"updated": {RecreateResult{Name: "app", Outcome: RecreateDone, Dependents: []RecreateResult{{Name: "a", Outcome: RecreateDone}}},
			"Container Updated", []string{"**app** runs the newest `img`", "Reconnected to its network: a"}, true},
		"stopped": {RecreateResult{Name: "app", Outcome: RecreateDone, Stopped: true}, "Container Updated", []string{"still stopped"}, true},
		"dependent lost": {RecreateResult{Name: "app", Outcome: RecreateDone, Dependents: []RecreateResult{{Name: "a", Outcome: RecreateFailed, Error: "boom"}}},
			"Container Updated", []string{"**a** could not be reconnected: boom"}, false},
		"rolled back": {RecreateResult{Name: "app", Outcome: RecreateRolledBack, Error: "it stopped"},
			"Update Failed", []string{"The previous version is back.", "Reason: it stopped"}, false},
		"failed":    {RecreateResult{Name: "app", Outcome: RecreateFailed, Error: "x"}, "Update Failed", []string{"needs a look"}, false},
		"refused":   {RecreateResult{Name: "app", Outcome: RecreateRefused, Error: "x"}, "", nil, true},
		"unchanged": {RecreateResult{Name: "app", Outcome: RecreateUnchanged}, "", nil, true},
	} {
		title, text, ok := updateMessage(c.res, "img")
		if title != c.title || ok != c.ok {
			t.Errorf("%s: %q ok=%v", name, title, ok)
		}
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: %q is missing in %q", name, w, text)
			}
		}
	}
}

func TestCNAFDetection(t *testing.T) {
	for ref, want := range map[string]bool{
		"ghcr.io/prophetse7en/containernetwork-autofix:dev": true,
		"buxxdev/containernetwork-autofix":                  true,
		"reg:5000/x/containernetwork-autofix@sha256:00":     true,
		"cnaf:dev":                  true,
		"ghcr.io/x/cnaf-dashboard":  false,
		"reg:5000/something/else:1": false,
	} {
		if isCNAFImage(ref) != want {
			t.Errorf("%s: want %v", ref, want)
		}
	}
	if got := strings.Join(cnafMasters([]string{"A=1", "MASTER_CONTAINER= vpn , vpn2,"}), "|"); got != "vpn|vpn2" {
		t.Errorf("masters = %s", got)
	}
	if got := cnafMasters(nil); len(got) != 1 || got[0] != "GluetunVPN" {
		t.Errorf("default = %v", got)
	}
}

func TestQuietDuringUpdate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "quiet")
	u := &ContainerUpdater{quiet: newQuietList(p)}
	if u.ignoresEvent("app", "stop") || !u.ignoresEvent("app"+backupSuffix, "stop") {
		t.Error("before: only the swap names are quiet")
	}
	u.active, u.job = true, &UpdateJob{Name: "app"}
	u.quiet.mute("app", time.Minute)
	if !u.ignoresEvent("app", "start") || !u.ignoresEvent("app", "health_status: unhealthy") || u.ignoresEvent("other", "stop") {
		t.Error("during: everything about app is quiet, nothing else")
	}
	if !u.Works("app") || !u.Works("app"+failedSuffix) || u.Works("other") {
		t.Error("Works")
	}
	if raw, _ := os.ReadFile(p); !strings.HasPrefix(string(raw), "app\t") {
		t.Errorf("file = %q", raw)
	}
	u.active = false
	if names := u.quiet.settle(time.Minute); len(names) != 1 || names[0] != "app" {
		t.Errorf("settled %v", names)
	}
	if !u.ignoresEvent("app", "start") || u.ignoresEvent("app", "health_status: unhealthy") {
		t.Error("after: late starts are quiet, a container that turns unhealthy is not")
	}
}

func TestSequencesWaitForUpdate(t *testing.T) {
	se := &SequenceExecutor{sequences: []Sequence{{ID: "s", Name: "s"}}}
	if !se.TryHold() {
		t.Fatal("nothing is running")
	}
	if se.TryHold() {
		t.Error("held twice")
	}
	if queued, err := se.RunOrQueue("s", "start"); !queued || err != nil {
		t.Errorf("queued=%v err=%v", queued, err)
	}
	se.startNextQueued()
	if len(se.Queue()) != 1 {
		t.Error("the run started during the update")
	}
	se.queue = nil
	se.ReleaseHold()
	if !se.TryHold() {
		t.Error("still held")
	}
}

func TestMarkUpdatedBeatsACheckInProgress(t *testing.T) {
	uc := &UpdateChecker{results: map[string]*UpdateStatus{"app": {HasUpdate: true, LocalDigest: "a", RemoteDigest: "b"}}, runStarted: time.Now().Add(-time.Second)}
	uc.MarkUpdated("app", time.Now())
	uc.setResult("app", &UpdateStatus{HasUpdate: true})
	if r := uc.results["app"]; r.HasUpdate || r.LocalDigest != "b" {
		t.Errorf("%+v", r)
	}
	uc.runStarted = time.Now().Add(time.Second)
	uc.setResult("app", &UpdateStatus{HasUpdate: true})
	if !uc.results["app"].HasUpdate {
		t.Error("a later check must count")
	}
}

func TestGuardDockerHost(t *testing.T) {
	if guardDockerHost("unix:///var/run/docker.sock") != nil {
		t.Error("the socket needs no guard")
	}
	box := func(name, ip, port string) container.InspectResponse {
		in := container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{Name: "/" + name, HostConfig: &container.HostConfig{}},
			Config:            &container.Config{},
			NetworkSettings:   &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"web": {IPAddress: ip, Aliases: []string{name + "-alias"}}}},
		}
		if port != "" {
			in.HostConfig.PortBindings = nat.PortMap{"2375/tcp": {{HostPort: port}}}
		}
		return in
	}
	proxy := box("dockerproxy", "172.18.0.2", "12375")
	for host, refused := range map[string]bool{
		"tcp://dockerproxy:2375": true, "tcp://dockerproxy-alias:2375": true, "tcp://172.18.0.2:2375": true,
		"tcp://192.0.2.10:12375": true, "tcp://192.0.2.10:2375": false,
	} {
		guard := guardDockerHost(host)
		if got := guard(proxy) != nil; got != refused {
			t.Errorf("%s: proxy refused = %v, want %v", host, got, refused)
		}
		if err := guard(box("web", "172.18.0.9", "8080")); err != nil {
			t.Errorf("%s: an ordinary container: %v", host, err)
		}
	}
}

func TestSavingResultsDuringACheck(t *testing.T) {
	uc := &UpdateChecker{results: map[string]*UpdateStatus{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 300 {
			uc.setResult(fmt.Sprint(i), &UpdateStatus{})
		}
	}()
	for range 50 {
		uc.MarkUpdated("app", time.Now())
	}
	<-done
}
