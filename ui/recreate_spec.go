package main

import (
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
)

// createSpec is everything needed to create a container that is set up the
// same way as an existing one.
type createSpec struct {
	config  *container.Config
	host    *container.HostConfig
	primary *network.NetworkingConfig            // network joined at create time, nil when Docker's default is right
	extra   map[string]*network.EndpointSettings // joined after create, before start
	// dropPrimary is set when the container was disconnected from the
	// network it was created on. Create joins that network, so it has to
	// be left again.
	dropPrimary string
}

// specFromInspect turns a container's inspect output into a createSpec.
//
// Inspect returns the image's defaults and the user's own settings merged
// into one. When imageID is another image than the container's, values that came from oldImg are taken
// out again, so that the defaults of the new image apply (a new PATH, a new
// entrypoint, a new version label). A value the user set to exactly the old
// default cannot be told apart from the default and follows the new image.
//
// repoint maps container IDs to their replacements, for containers that
// share another container's network, IPC or PID namespace.
func specFromInspect(info container.InspectResponse, imageRef, imageID string, oldImg *image.InspectResponse, repoint map[string]string) (*createSpec, error) {
	if info.ContainerJSONBase == nil || info.Config == nil || info.HostConfig == nil {
		return nil, fmt.Errorf("docker returned an incomplete description of the container")
	}

	// Deep copies: the inspect data is still needed unchanged.
	cfg, host := &container.Config{}, &container.HostConfig{}
	if err := jsonCopy(info.Config, cfg); err != nil {
		return nil, err
	}
	if err := jsonCopy(info.HostConfig, host); err != nil {
		return nil, err
	}

	cfg.Image = imageRef
	cfg.OnBuild = nil
	if imageID != info.Image {
		if oldImg == nil {
			return nil, fmt.Errorf("the current image is gone, so its defaults cannot be told apart from the container's own settings")
		}
		dropImageDefaults(cfg, oldImg)
	}

	// The default hostname is the short container ID. Keep only a name the
	// user picked.
	if len(info.ID) >= 12 && cfg.Hostname == info.ID[:12] {
		cfg.Hostname = ""
	}

	host.NetworkMode = container.NetworkMode(repointMode(string(host.NetworkMode), repoint))
	host.IpcMode = container.IpcMode(repointMode(string(host.IpcMode), repoint))
	host.PidMode = container.PidMode(repointMode(string(host.PidMode), repoint))
	if host.UTSMode.IsHost() {
		cfg.Hostname, cfg.Domainname = "", ""
	}

	host.Links = createLinks(host.Links)
	keepAnonymousVolumes(info.Mounts, cfg, host)

	spec := &createSpec{config: cfg, host: host}
	if host.NetworkMode.IsContainer() {
		// These belong to the container that owns the network, and Docker
		// refuses them here. Inspect shows them anyway.
		cfg.Hostname, cfg.Domainname, cfg.MacAddress = "", "", ""
		cfg.ExposedPorts = nil
		host.PortBindings = nil
		host.PublishAllPorts = false
		return spec, nil
	}
	if host.NetworkMode.IsHost() || host.NetworkMode.IsNone() || info.NetworkSettings == nil {
		cfg.MacAddress = ""
		return spec, nil
	}
	spec.addNetworks(info)
	return spec, nil
}

// addNetworks splits the container's networks into the one joined at create
// time and the rest. Only settings the user can make are carried over, not
// addresses Docker handed out.
func (s *createSpec) addNetworks(info container.InspectResponse) {
	mode := string(s.host.NetworkMode)
	if mode == "" || mode == "default" {
		mode = "bridge"
	}
	s.extra = make(map[string]*network.EndpointSettings)
	found := false
	for name, ep := range info.NetworkSettings.Networks {
		if ep == nil {
			continue
		}
		es := endpointForCreate(ep, info.ID)
		if name != mode && (ep.NetworkID == "" || ep.NetworkID != mode) {
			s.extra[name] = es
			continue
		}
		found = true
		// Docker lists a MAC address in Config only when the user chose
		// it. The endpoint shows the random ones too.
		es.MacAddress = s.config.MacAddress
		if name == "bridge" {
			// The default bridge takes no aliases or fixed addresses.
			es = &network.EndpointSettings{MacAddress: es.MacAddress, GwPriority: es.GwPriority}
		}
		s.primary = &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{mode: es},
		}
	}
	if !found {
		s.dropPrimary = mode
	}
}

func endpointForCreate(ep *network.EndpointSettings, oldID string) *network.EndpointSettings {
	out := &network.EndpointSettings{
		Links:      append([]string(nil), ep.Links...),
		GwPriority: ep.GwPriority,
	}
	if ep.IPAMConfig != nil {
		out.IPAMConfig = ep.IPAMConfig.Copy()
	}
	if len(ep.DriverOpts) > 0 {
		out.DriverOpts = make(map[string]string, len(ep.DriverOpts))
		for k, v := range ep.DriverOpts {
			out.DriverOpts[k] = v
		}
	}
	for _, a := range ep.Aliases {
		// Older Docker versions list the short container ID as an alias.
		if len(oldID) >= 12 && a == oldID[:12] {
			continue
		}
		out.Aliases = append(out.Aliases, a)
	}
	return out
}

// dropImageDefaults removes from cfg what the image supplied, leaving what
// the user set.
func dropImageDefaults(cfg *container.Config, img *image.InspectResponse) {
	ic := img.Config
	if ic == nil {
		return
	}
	fromImage := make(map[string]bool, len(ic.Env))
	for _, e := range ic.Env {
		fromImage[e] = true
	}
	var env []string
	for _, e := range cfg.Env {
		if !fromImage[e] {
			env = append(env, e)
		}
	}
	cfg.Env = env

	for k, v := range ic.Labels {
		if cur, ok := cfg.Labels[k]; ok && cur == v {
			delete(cfg.Labels, k)
		}
	}
	for p := range cfg.ExposedPorts {
		if _, ok := ic.ExposedPorts[string(p)]; ok {
			delete(cfg.ExposedPorts, p)
		}
	}
	for v := range ic.Volumes {
		delete(cfg.Volumes, v)
	}

	// The image's command only applies together with its own entrypoint, so
	// with a custom entrypoint both stay as they are.
	if sameStrings(cfg.Entrypoint, ic.Entrypoint) {
		cfg.Entrypoint = nil
		if sameStrings(cfg.Cmd, ic.Cmd) {
			cfg.Cmd = nil
		}
	}
	if cfg.WorkingDir == ic.WorkingDir {
		cfg.WorkingDir = ""
	}
	if cfg.User == ic.User {
		cfg.User = ""
	}
	if cfg.StopSignal == ic.StopSignal {
		cfg.StopSignal = ""
	}
	if sameStrings(cfg.Shell, ic.Shell) {
		cfg.Shell = nil
	}

	// Docker fills empty healthcheck fields from the image one by one, so a
	// container that only overrides the interval keeps just that.
	if h, ih := cfg.Healthcheck, ic.Healthcheck; h != nil && ih != nil {
		if sameStrings(h.Test, ih.Test) {
			h.Test = nil
		}
		if h.Interval == ih.Interval {
			h.Interval = 0
		}
		if h.Timeout == ih.Timeout {
			h.Timeout = 0
		}
		if h.StartPeriod == ih.StartPeriod {
			h.StartPeriod = 0
		}
		if h.StartInterval == ih.StartInterval {
			h.StartInterval = 0
		}
		if h.Retries == ih.Retries {
			h.Retries = 0
		}
		if reflect.DeepEqual(*h, container.HealthConfig{}) {
			cfg.Healthcheck = nil
		}
	}
}

// keepAnonymousVolumes attaches volumes without a name of their own to the
// new container. Docker would otherwise create empty ones and the data
// would stay behind in the old volumes.
func keepAnonymousVolumes(mounts []container.MountPoint, cfg *container.Config, host *container.HostConfig) {
	taken := make(map[string]bool)
	for _, b := range host.Binds {
		if dst := bindTarget(b); dst != "" {
			taken[path.Clean(dst)] = true
		}
	}
	for dst := range host.Tmpfs {
		taken[path.Clean(dst)] = true
	}
	volumeAt := make(map[string]string)
	for _, m := range mounts {
		if m.Type == mount.TypeVolume && m.Name != "" {
			volumeAt[path.Clean(m.Destination)] = m.Name
		}
	}
	for i := range host.Mounts {
		m := &host.Mounts[i]
		dst := path.Clean(m.Target)
		taken[dst] = true
		if m.Type == mount.TypeVolume && m.Source == "" {
			m.Source = volumeAt[dst]
		}
	}
	for _, m := range mounts {
		dst := path.Clean(m.Destination)
		if m.Type != mount.TypeVolume || m.Name == "" || taken[dst] {
			continue
		}
		bind := m.Name + ":" + m.Destination
		if !m.RW {
			bind += ":ro"
		}
		host.Binds = append(host.Binds, bind)
		delete(cfg.Volumes, m.Destination)
	}
}

// bindTarget returns the path inside the container of a
// source:target[:options] bind.
func bindTarget(bind string) string {
	parts := strings.Split(bind, ":")
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

// createLinks rewrites links from how inspect shows them (/db:/app/alias)
// to how create wants them (db:alias).
func createLinks(links []string) []string {
	var out []string
	for _, l := range links {
		target, alias, ok := strings.Cut(l, ":")
		if !ok {
			out = append(out, l)
			continue
		}
		out = append(out, strings.TrimPrefix(target, "/")+":"+path.Base(alias))
	}
	return out
}

func repointMode(mode string, repoint map[string]string) string {
	if id, ok := strings.CutPrefix(mode, "container:"); ok {
		if to, ok := repoint[id]; ok {
			return "container:" + to
		}
	}
	return mode
}

// namespaceTargets returns the containers whose network, IPC or PID
// namespace a container shares, as written in its settings.
func namespaceTargets(host *container.HostConfig) []string {
	if host == nil {
		return nil
	}
	var out []string
	for _, m := range []string{string(host.NetworkMode), string(host.IpcMode), string(host.PidMode)} {
		if id, ok := strings.CutPrefix(m, "container:"); ok {
			out = append(out, id)
		}
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func jsonCopy(from, to any) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return fmt.Errorf("copy container settings: %w", err)
	}
	if err := json.Unmarshal(raw, to); err != nil {
		return fmt.Errorf("copy container settings: %w", err)
	}
	return nil
}
