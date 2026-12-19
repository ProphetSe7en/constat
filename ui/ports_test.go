package main

import (
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

func portBox(id, name, state, mode string) portContainer {
	in := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:         id,
			Name:       "/" + name,
			State:      &container.State{Status: state},
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(mode)},
		},
		Config:          &container.Config{ExposedPorts: nat.PortSet{}},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{}},
	}
	return portContainer{inspect: in, name: name}
}

func TestBuildPortList(t *testing.T) {
	// Running, published on tcp and udp and on IPv4 and IPv6: one row.
	web := portBox("aaaa1111aaaa1111", "web", "running", "bridge")
	web.inspect.NetworkSettings.Ports = nat.PortMap{
		"443/tcp": {{HostIP: "0.0.0.0", HostPort: "443"}, {HostIP: "::", HostPort: "443"}},
		"443/udp": {{HostIP: "0.0.0.0", HostPort: "443"}},
	}
	// Stopped: the port from its settings.
	old := portBox("bbbb2222bbbb2222", "old", "exited", "proxynet")
	old.inspect.HostConfig.PortBindings = nat.PortMap{"6075/tcp": {{HostPort: "6071"}}}
	// VPN with a dependent, referenced by ID.
	vpn := portBox("cccc3333cccc3333", "vpn", "running", "bridge")
	vpn.inspect.NetworkSettings.Ports = nat.PortMap{"8080/tcp": {{HostIP: "0.0.0.0", HostPort: "8080"}}}
	qbit := portBox("dddd4444dddd4444", "qbit", "running", "container:cccc3333cccc3333")
	qbit.inspect.Config.ExposedPorts = nat.PortSet{"9999/tcp": {}}
	// Host network: the image's ports.
	plex := portBox("eeee5555eeee5555", "plex", "running", "host")
	plex.inspect.Config.ExposedPorts = nat.PortSet{"32400/tcp": {}}
	// Own address.
	lan := portBox("ffff6666ffff6666", "lan", "running", "br0")
	lan.inspect.Config.ExposedPorts = nat.PortSet{"80/tcp": {}}
	lan.inspect.NetworkSettings.Networks["br0"] = &network.EndpointSettings{IPAddress: "10.0.0.9"}
	// Ignored: no network.
	none := portBox("9999777799997777", "none", "running", "none")
	none.inspect.Config.ExposedPorts = nat.PortSet{"1/tcp": {}}

	got := buildPortList([]portContainer{web, old, vpn, qbit, plex, lan, none}, map[string]string{"br0": "macvlan", "proxynet": "bridge"})
	want := []PortEntry{
		{HostPort: 80, ContainerPort: 80, Protocols: []string{"tcp"}, Container: "lan", State: "running", Source: "own-ip", IP: "10.0.0.9"},
		{HostPort: 443, ContainerPort: 443, Protocols: []string{"tcp", "udp"}, Container: "web", State: "running", Source: "published"},
		{HostPort: 6071, ContainerPort: 6075, Protocols: []string{"tcp"}, Container: "old", State: "exited", Source: "published"},
		{HostPort: 8080, ContainerPort: 8080, Protocols: []string{"tcp"}, Container: "vpn", State: "running", Source: "published", Via: []string{"qbit"}},
		{HostPort: 32400, ContainerPort: 32400, Protocols: []string{"tcp"}, Container: "plex", State: "running", Source: "host"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}
