package main

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sort"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
)

// Container represents a Docker container with its current state and stats
type Container struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Image           string  `json:"image"`
	State           string  `json:"state"`
	Health          string  `json:"health"`
	HasRestartLabel bool    `json:"hasRestartLabel"`
	HasLabel        bool    `json:"hasLabel"`
	Uptime          string  `json:"uptime"`
	StartedAt       string  `json:"startedAt"`
	CPU             float64 `json:"cpu"`
	Memory          uint64  `json:"memory"`
	MemoryLimit     uint64  `json:"memoryLimit"`
	MemoryTotal     uint64  `json:"memoryTotal,omitempty"`  // as docker stats; Memory is process memory
	MemoryCache     uint64  `json:"memoryCache,omitempty"`  // active file cache
	MemoryKernel    uint64  `json:"memoryKernel,omitempty"` // page tables, slab and other kernel memory
	AvgCPU          float64     `json:"avgCpu"`
	AvgMemory       uint64      `json:"avgMemory"`
	NetRxRate       float64     `json:"netRxRate"`
	NetTxRate       float64     `json:"netTxRate"`
	DiskReadRate    float64     `json:"diskReadRate"`
	DiskWriteRate   float64     `json:"diskWriteRate"`
	Networks        []string    `json:"networks"`
	RecentStats     []StatPoint `json:"recentStats,omitempty"`
	Created         string      `json:"created,omitempty"`
	RestartPolicy   string      `json:"restartPolicy"`
	HealthcheckCmd  string      `json:"healthcheckCmd"`
	Icon            string      `json:"icon,omitempty"`
	NetParent       string      `json:"netParent,omitempty"`     // parent container name when using container:X network mode
	NetParentDown   bool        `json:"netParentDown,omitempty"` // true when network parent container is not running
	Status          string      `json:"status,omitempty"`    // transient status: stopped-health, stopped-mem
	LabelKeys       []string    `json:"labelKeys,omitempty"` // label names only, for search; values can hold secrets
	InternalPorts   []uint16    `json:"-"`                   // internal container ports, used for healthcheck suggestions
}

// ListContainers returns all containers with their current state and resource usage
func (app *App) ListContainers(ctx context.Context) ([]Container, error) {
	raw, err := app.docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("container list: %w", err)
	}

	// Build ID→name lookup for resolving container:ID network modes
	idToName := make(map[string]string, len(raw))
	for _, c := range raw {
		if len(c.Names) > 0 {
			n := strings.TrimPrefix(c.Names[0], "/")
			idToName[c.ID] = n
			// Also map short ID (12 chars)
			if len(c.ID) > 12 {
				idToName[c.ID[:12]] = n
			}
		}
	}

	// The old container of an update in progress is not a container of its own.
	raw = slices.DeleteFunc(raw, func(c container.Summary) bool {
		if len(c.Names) == 0 {
			return false
		}
		n := strings.TrimPrefix(c.Names[0], "/")
		return n == unraidHelper || n == unraidDisksHelper || isSwapName(n) && app.updater.Works(n)
	})

	containers := make([]Container, len(raw))
	cfg, cfgErr := ReadConfig(configPath)
	if cfgErr != nil {
		cfg = nil
	}
	restartLabel := app.restartLabelFrom(cfg)

	for i, c := range raw {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}

		// Get detailed inspect for health, labels, restart policy
		inspect, err := app.docker.ContainerInspect(ctx, c.ID)
		if err != nil {
			continue
		}

		health := "none"
		if inspect.State.Health != nil {
			health = string(inspect.State.Health.Status)
		}

		hasLabel := false
		if v, ok := inspect.Config.Labels[restartLabel]; ok && v == "true" {
			hasLabel = true
		}
		effectiveRestart := hasLabel && !app.isRestartDisabled(name)

		uptime := ""
		startedAt := ""
		if c.State == "running" && inspect.State.StartedAt != "" {
			t, err := time.Parse(time.RFC3339Nano, inspect.State.StartedAt)
			if err == nil {
				uptime = formatUptime(time.Since(t))
				startedAt = inspect.State.StartedAt
			}
		}

		restartPolicy := ""
		if inspect.HostConfig != nil {
			restartPolicy = string(inspect.HostConfig.RestartPolicy.Name)
		}

		icon := inspect.Config.Labels["net.unraid.docker.icon"]

		healthcheckCmd := ""
		if inspect.Config.Healthcheck != nil && len(inspect.Config.Healthcheck.Test) > 1 {
			healthcheckCmd = strings.Join(inspect.Config.Healthcheck.Test[1:], " ")
		}

		// Collect internal (private) TCP ports from port bindings for healthcheck suggestions
		var internalPorts []uint16
		for _, p := range c.Ports {
			if p.Type == "tcp" && p.PrivatePort > 0 {
				// Deduplicate (same private port can appear multiple times with different host bindings)
				found := false
				for _, existing := range internalPorts {
					if existing == p.PrivatePort {
						found = true
						break
					}
				}
				if !found {
					internalPorts = append(internalPorts, p.PrivatePort)
				}
			}
		}

		var networks []string
		if inspect.NetworkSettings != nil {
			for netName := range inspect.NetworkSettings.Networks {
				networks = append(networks, netName)
			}
			sort.Strings(networks)
		}
		// Containers using another container's network (e.g. container:vpn-gateway)
		netParent := ""
		if len(networks) == 0 && inspect.HostConfig != nil {
			mode := string(inspect.HostConfig.NetworkMode)
			if strings.HasPrefix(mode, "container:") {
				ref := strings.TrimPrefix(mode, "container:")
				if resolved, ok := idToName[ref]; ok {
					ref = resolved
				}
				netParent = ref
				networks = []string{"→ " + ref}
			} else if mode == "host" {
				networks = []string{"host"}
			}
		}

		// Get transient status (stopped-health, stopped-mem) if available
		containerStatus := ""
		if app.stats != nil {
			containerStatus = app.stats.GetContainerStatus(name)
		}

		containers[i] = Container{
			ID:              c.ID[:12],
			Name:            name,
			Image:           c.Image,
			State:           c.State,
			Health:          health,
			HasRestartLabel: effectiveRestart,
			HasLabel:        hasLabel,
			Uptime:          uptime,
			StartedAt:       startedAt,
			Created:         inspect.Created,
			RestartPolicy:   restartPolicy,
			HealthcheckCmd:  healthcheckCmd,
			Icon:            icon,
			NetParent:       netParent,
			Status:          containerStatus,
			InternalPorts:   internalPorts,
			Networks:        networks,
			LabelKeys:       labelKeys(inspect.Config.Labels),
		}

		// Read live stats from StatsCollector (no Docker API calls, keyed by name)
		if c.State == "running" && app.stats != nil {
			if live, ok := app.stats.GetLatest(name); ok {
				containers[i].CPU = live.CPU
				containers[i].Memory = live.Memory
				containers[i].MemoryLimit = live.MemoryLimit
				containers[i].MemoryTotal = live.MemoryTotal
				containers[i].MemoryCache = live.MemoryCache
				containers[i].MemoryKernel = live.MemoryKernel
				containers[i].NetRxRate = live.NetRxRate
				containers[i].NetTxRate = live.NetTxRate
				containers[i].DiskReadRate = live.DiskReadRate
				containers[i].DiskWriteRate = live.DiskWriteRate
			}
			if avgCPU, avgMem, ok := app.stats.GetAverage(name); ok {
				containers[i].AvgCPU = avgCPU
				containers[i].AvgMemory = avgMem
			}
			containers[i].RecentStats = app.stats.GetRecentStats(name, 20)
		}
	}

	// Filter out empty entries (from failed inspects)
	result := make([]Container, 0, len(containers))
	for _, c := range containers {
		if c.Name != "" {
			result = append(result, c)
		}
	}

	// Mark containers whose network parent is not running
	nameToState := make(map[string]string, len(result))
	for _, c := range result {
		nameToState[c.Name] = c.State
	}
	for i := range result {
		if result[i].NetParent != "" {
			if parentState, ok := nameToState[result[i].NetParent]; !ok || parentState != "running" {
				result[i].NetParentDown = true
			}
		}
	}

	return result, nil
}

// calculateCPUPercent computes CPU usage percentage (same formula as docker stats)
func calculateCPUPercent(stats *container.StatsResponse) float64 {
	cpuDelta := float64(stats.CPUStats.CPUUsage.TotalUsage - stats.PreCPUStats.CPUUsage.TotalUsage)
	systemDelta := float64(stats.CPUStats.SystemUsage - stats.PreCPUStats.SystemUsage)

	if systemDelta > 0.0 && cpuDelta > 0.0 {
		cpuCount := float64(stats.CPUStats.OnlineCPUs)
		if cpuCount == 0 {
			cpuCount = float64(len(stats.CPUStats.CPUUsage.PercpuUsage))
		}
		if cpuCount == 0 {
			cpuCount = float64(runtime.NumCPU())
		}
		pct := (cpuDelta / systemDelta) * cpuCount * 100.0
		// Clamp to sane range — Docker can report bogus deltas on first read or clock skew
		if pct > cpuCount*100.0 {
			return 0.0
		}
		return pct
	}
	return 0.0
}

// memParts splits a container's memory use.
//   - total: usage minus inactive file cache, the number docker stats shows.
//   - process: what the processes themselves hold (anon + shmem). Leaves
//     out file cache and kernel memory, such as the page tables a program
//     that memory-maps large files (libtorrent 2) builds up.
//   - cache: active file cache.
//   - kernel: the rest of the cgroup's charge (page tables, slab, ...).
type memParts struct {
	total, process, cache, kernel uint64
}

func memBreakdown(stats *container.StatsResponse) memParts {
	p := memParts{total: calculateMemUsage(stats)}
	s := stats.MemoryStats.Stats
	if anon, ok := s["anon"]; ok { // cgroup v2
		p.process = anon + s["shmem"]
		p.cache = s["active_file"]
		used := anon + s["file"]
		if stats.MemoryStats.Usage > used {
			p.kernel = stats.MemoryStats.Usage - used
		}
	} else if rss, ok := s["rss"]; ok { // cgroup v1
		p.process = rss + s["shmem"]
		p.cache = s["active_file"]
	} else {
		p.process = p.total
	}
	if p.process > p.total && p.total > 0 {
		p.process = p.total
	}
	return p
}

// calculateMemUsage returns memory usage minus cache
func calculateMemUsage(stats *container.StatsResponse) uint64 {
	usage := stats.MemoryStats.Usage
	// Subtract inactive_file cache if available
	if cache, ok := stats.MemoryStats.Stats["inactive_file"]; ok {
		if usage > cache {
			usage -= cache
		}
	}
	return usage
}

// formatUptime formats a duration into a human-readable string
// blkioTotals sums the bytes read and written across every block device
// in the stats' io_service_bytes_recursive list. cgroup v2 reports "read"
// and "write", v1 "Read" and "Write"; v1 also lists "Total", which is
// skipped so nothing is counted twice.
func blkioTotals(stats *container.StatsResponse) (read, write uint64) {
	for _, e := range stats.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(e.Op) {
		case "read":
			read += e.Value
		case "write":
			write += e.Value
		}
	}
	return read, write
}

// counterRate turns two readings of a growing counter into a per-second
// rate. A counter that went backwards (container restart) gives 0.
func counterRate(cur, prev uint64, elapsed float64) float64 {
	if cur < prev || elapsed <= 0 {
		return 0
	}
	return float64(cur-prev) / elapsed
}

// diskSmoothSeconds is the time constant of the live disk rate. Disk I/O
// comes in short bursts, so the rate of the last stats sample (about one
// second) is zero most of the time; the live value is an exponential
// moving average over roughly this many seconds instead.
const diskSmoothSeconds = 20.0

// smoothRate folds a new per-second sample into the moving average,
// weighted by how much time the sample covers.
func smoothRate(prev, sample, elapsed float64) float64 {
	if elapsed <= 0 {
		return prev
	}
	alpha := 1 - math.Exp(-elapsed/diskSmoothSeconds)
	v := prev + alpha*(sample-prev)
	if v < 1 {
		return 0
	}
	return v
}

func formatUptime(d time.Duration) string {
	days := int(d.Hours() / 24)
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

// labelKeys returns the sorted label names of a container. Only the names
// go to the browser: label values can carry credentials (for example a
// reverse proxy's basic auth users).
func labelKeys(labels map[string]string) []string {
	if len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
