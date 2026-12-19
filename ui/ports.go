package main

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
)

// PortEntry is one port a container publishes or listens on, for the
// Ports view on the Network tab.
type PortEntry struct {
	HostIP        string   `json:"hostIP,omitempty"` // empty = every address on the host
	HostPort      int      `json:"hostPort"`         // 0 = Docker picks one when the container starts
	ContainerPort int      `json:"containerPort"`
	Protocols     []string `json:"protocols"` // tcp, udp, sctp
	Container     string   `json:"container"`
	State         string   `json:"state"`
	Via           []string `json:"via,omitempty"` // containers that use this container's network
	Source        string   `json:"source"`        // published, host, own-ip
	IP            string   `json:"ip,omitempty"`  // the container's own address, for own-ip
}

// portContainer is what buildPortList needs from one inspected container.
type portContainer struct {
	inspect container.InspectResponse
	name    string
}

func (app *App) handlePorts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	raw, err := app.docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		writeError(w, 500, "Failed to list containers")
		return
	}
	var list []portContainer
	for _, c := range raw {
		in, err := app.docker.ContainerInspect(ctx, c.ID)
		if err != nil || in.ContainerJSONBase == nil {
			continue
		}
		list = append(list, portContainer{inspect: in, name: strings.TrimPrefix(in.Name, "/")})
	}
	drivers := map[string]string{}
	if nets, err := app.docker.NetworkList(ctx, networkListOptions()); err == nil {
		for _, n := range nets {
			drivers[n.Name] = n.Driver
		}
	}
	writeJSON(w, map[string]any{"ports": buildPortList(list, drivers)})
}

// buildPortList turns inspected containers into one row per port.
//
// Published ports come from the running container's port map, or from its
// settings while it is stopped, since the port is taken again when it starts.
// Containers on the host network or with their own address (macvlan, ipvlan)
// publish nothing; Docker only knows the ports their image declares, so those
// rows are marked as such. A container that uses another container's network
// has its ports on that container, and is listed there under Via.
func buildPortList(list []portContainer, drivers map[string]string) []PortEntry {
	idToName := map[string]string{}
	for _, c := range list {
		idToName[c.inspect.ID] = c.name
	}
	via := map[string][]string{}
	for _, c := range list {
		if c.inspect.HostConfig == nil {
			continue
		}
		mode := string(c.inspect.HostConfig.NetworkMode)
		if !strings.HasPrefix(mode, "container:") {
			continue
		}
		ref := strings.TrimPrefix(mode, "container:")
		parent := ref
		for id, n := range idToName {
			if id == ref || n == ref || (len(ref) >= 12 && strings.HasPrefix(id, ref)) {
				parent = n
				break
			}
		}
		via[parent] = append(via[parent], c.name)
	}
	for k := range via {
		sort.Strings(via[k])
	}

	type key struct {
		ip              string
		host, container int
		name            string
	}
	rows := map[key]*PortEntry{}
	var order []key
	add := func(k key, proto string, e PortEntry) {
		if r, ok := rows[k]; ok {
			for _, p := range r.Protocols {
				if p == proto {
					return
				}
			}
			r.Protocols = append(r.Protocols, proto)
			sort.Strings(r.Protocols)
			return
		}
		e.Protocols = []string{proto}
		rows[k] = &e
		order = append(order, k)
	}

	for _, c := range list {
		in := c.inspect
		if in.HostConfig == nil || in.State == nil {
			continue
		}
		state := in.State.Status
		mode := string(in.HostConfig.NetworkMode)
		if strings.HasPrefix(mode, "container:") || mode == "none" {
			continue
		}
		base := PortEntry{Container: c.name, State: state, Via: via[c.name]}

		if mode == "host" {
			for _, p := range exposed(in) {
				e := base
				e.Source, e.HostPort, e.ContainerPort = "host", p.Int(), p.Int()
				add(key{"", p.Int(), p.Int(), c.name}, p.Proto(), e)
			}
			continue
		}

		// Ports published on the host.
		bindings := in.HostConfig.PortBindings
		if state == "running" && in.NetworkSettings != nil && len(in.NetworkSettings.Ports) > 0 {
			bindings = in.NetworkSettings.Ports
		}
		for p, bs := range bindings {
			for _, b := range bs {
				hp, _ := strconv.Atoi(b.HostPort)
				ip := b.HostIP
				if ip == "0.0.0.0" || ip == "::" {
					ip = ""
				}
				e := base
				e.Source, e.HostIP, e.HostPort, e.ContainerPort = "published", ip, hp, p.Int()
				add(key{ip, hp, p.Int(), c.name}, p.Proto(), e)
			}
		}

		// Own address on the LAN: the image's ports on that address.
		if in.NetworkSettings != nil {
			for netName, n := range in.NetworkSettings.Networks {
				d := drivers[netName]
				if d != "macvlan" && d != "ipvlan" {
					continue
				}
				ip := ""
				if n != nil {
					ip = n.IPAddress
					if ip == "" && n.IPAMConfig != nil {
						ip = n.IPAMConfig.IPv4Address
					}
				}
				for _, p := range exposed(in) {
					e := base
					e.Source, e.IP, e.HostPort, e.ContainerPort = "own-ip", ip, p.Int(), p.Int()
					add(key{"own:" + ip, p.Int(), p.Int(), c.name}, p.Proto(), e)
				}
			}
		}
	}

	out := make([]PortEntry, 0, len(order))
	for _, k := range order {
		out = append(out, *rows[k])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].HostPort != out[j].HostPort {
			return out[i].HostPort < out[j].HostPort
		}
		if out[i].Container != out[j].Container {
			return out[i].Container < out[j].Container
		}
		return out[i].ContainerPort < out[j].ContainerPort
	})
	return out
}

// exposed lists the ports a container declares (image EXPOSE plus --expose).
func exposed(in container.InspectResponse) []nat.Port {
	if in.Config == nil {
		return nil
	}
	var ps []nat.Port
	for p := range in.Config.ExposedPorts {
		ps = append(ps, p)
	}
	return ps
}
