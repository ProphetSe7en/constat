package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/pkg/stdcopy"
)

// Disks shows the load on each physical disk of the host. The kernel keeps
// I/O counters per disk in /sys/block, which a container can read. On Unraid
// the array devices (md*) report nothing, so the array is measured on the
// disks beneath it, and the names (parity, disk1, cache) come from Unraid's
// disks.ini, read by a short-lived helper container because Constat does not
// have that file itself.

const (
	diskSampleEvery  = 5 * time.Second
	diskHistoryEvery = 30 * time.Second
	diskPersistEvery = 5 * time.Minute
	diskRecentAge    = 24 * 60 * 60 // seconds kept at full resolution
	diskOldBucket    = 300          // older points are averaged per 5 minutes
	diskMaxAge       = 7 * 24 * 60 * 60
	diskHistoryPath  = "/config/disk-history.json"
	// diskSpinMaxAge is how old the spin status may get while someone looks
	// at the Disks tab before Unraid's file is read again.
	diskSpinMaxAge = time.Minute

	unraidDisksHost = "/var/local/emhttp/disks.ini"
	unraidDisksPath = "/disks.ini" // in the helper
	// unraidDisksHelper is the container that reads the file.
	unraidDisksHelper = "constat-disks"
	// unraidDisksArg makes the program do the helper's work and stop.
	unraidDisksArg = "read-unraid-disks"
)

// diskNamePattern matches whole disks, not partitions, loop or md devices.
var diskNamePattern = regexp.MustCompile(`^(sd[a-z]+|nvme[0-9]+n[0-9]+|vd[a-z]+|xvd[a-z]+|hd[a-z]+|mmcblk[0-9]+)$`)

// diskCounters is one reading of /sys/block/<dev>/stat.
type diskCounters struct {
	ios       uint64 // reads + writes completed
	readB     uint64
	writeB    uint64
	busyMs    uint64 // time the disk had I/O in flight
	timeMs    int64
	available bool
}

// sysDisk is what the kernel tells about a disk.
type sysDisk struct {
	Dev   string
	ID    string // stable over reboots, unlike sdX
	Model string
	Size  uint64
	SSD   bool
}

// unraidDisk is one device from Unraid's disks.ini.
type unraidDisk struct {
	Name     string `json:"name"`
	Idx      int    `json:"idx"`
	Device   string `json:"device"`
	Type     string `json:"type"`
	SpunDown bool   `json:"spunDown"`
	Temp     int    `json:"temp"` // -1 when not known
	Status   string `json:"status"`
}

// DiskPoint is one history point.
type DiskPoint struct {
	T int64   `json:"t"`
	R uint64  `json:"dr"` // read bytes/s
	W uint64  `json:"dw"` // write bytes/s
	B float64 `json:"b"`  // busy %
}

// DiskInfo is one disk as the page shows it.
type DiskInfo struct {
	ID       string  `json:"id"`
	Dev      string  `json:"dev"`
	Name     string  `json:"name"`  // Unraid name, or the device
	Group    string  `json:"group"` // parity, array, pool, boot, other
	Pool     string  `json:"pool,omitempty"`
	Order    int     `json:"order"`
	Model    string  `json:"model"`
	Size     uint64  `json:"size"`
	SSD      bool    `json:"ssd"`
	Read     float64 `json:"read"`  // bytes/s
	Write    float64 `json:"write"` // bytes/s
	Busy     float64 `json:"busy"`  // %
	Spin     string  `json:"spin,omitempty"`
	Temp     int     `json:"temp"`
	Status   string  `json:"status,omitempty"`
	Assigned bool    `json:"assigned"`
}

// DisksReply is GET /api/disks.
type DisksReply struct {
	Disks   []DiskInfo `json:"disks"`
	Unraid  bool       `json:"unraid"`
	ReadAt  int64      `json:"readAt,omitempty"` // when Unraid's file was read
	Problem string     `json:"problem,omitempty"`
	Off     bool       `json:"off,omitempty"` // turned off in the settings
}

type diskHistory struct {
	Recent []DiskPoint `json:"recent"`
	Old    []DiskPoint `json:"old"`
}

// DiskMonitor samples the disks and keeps their history.
type DiskMonitor struct {
	app     *App
	sysRoot string // /sys/block, a different folder in tests

	mu       sync.Mutex
	disks    map[string]sysDisk // by device
	prev     map[string]diskCounters
	live     map[string]DiskInfo // by device, rates only
	histPrev map[string]diskCounters
	history  map[string]*diskHistory // by ID

	unraid      []unraidDisk
	unraidAt    time.Time
	unraidIOs   map[string]uint64 // I/O count per device when the file was read
	unraidErr   string
	reading     bool
	wantedAt    time.Time // someone looked at the Disks tab
	devicesSeen string
	readUnraid  func(ctx context.Context) ([]unraidDisk, error)
	off         bool // the Disks tab is turned off in the settings
}

// NewDiskMonitor makes the monitor and loads the saved history.
func NewDiskMonitor(app *App) *DiskMonitor {
	m := &DiskMonitor{
		app:      app,
		sysRoot:  "/sys/block",
		disks:    map[string]sysDisk{},
		prev:     map[string]diskCounters{},
		live:     map[string]DiskInfo{},
		histPrev: map[string]diskCounters{},
		history:  map[string]*diskHistory{},
	}
	m.readUnraid = m.runUnraidHelper
	m.load()
	return m
}

// Run samples until ctx ends.
func (m *DiskMonitor) Run(ctx context.Context) {
	sample := time.NewTicker(diskSampleEvery)
	defer sample.Stop()
	hist := time.NewTicker(diskHistoryEvery)
	defer hist.Stop()
	persist := time.NewTicker(diskPersistEvery)
	defer persist.Stop()

	if m.Enabled() {
		m.sample(time.Now())
		m.appendHistory(time.Now())
	}
	for {
		select {
		case <-ctx.Done():
			m.save()
			return
		case now := <-sample.C:
			if m.Enabled() {
				m.sample(now)
				m.maybeReadUnraid(ctx, now)
			}
		case now := <-hist.C:
			if m.Enabled() {
				m.appendHistory(now)
			}
		case <-persist.C:
			m.save()
		}
	}
}

// Enabled reports whether the Disks tab is on.
func (m *DiskMonitor) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.off
}

// SetEnabled turns sampling and the Unraid helper on or off. The saved
// history is kept. Turned back on, the counters start afresh, so the
// time it was off does not show up as one long average.
func (m *DiskMonitor) SetEnabled(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.off == !on {
		return
	}
	m.off = !on
	m.prev = map[string]diskCounters{}
	m.histPrev = map[string]diskCounters{}
	m.live = map[string]DiskInfo{}
	m.devicesSeen = ""
	m.unraidErr = ""
}

// ---- kernel ----

// listDisks finds the physical disks.
func (m *DiskMonitor) listDisks() map[string]sysDisk {
	out := map[string]sysDisk{}
	entries, err := os.ReadDir(m.sysRoot)
	if err != nil {
		return out
	}
	for _, e := range entries {
		dev := e.Name()
		if !diskNamePattern.MatchString(dev) {
			continue
		}
		dir := filepath.Join(m.sysRoot, dev)
		sectors, _ := strconv.ParseUint(readTrim(filepath.Join(dir, "size")), 10, 64)
		if sectors == 0 {
			continue // an empty card reader slot
		}
		d := sysDisk{Dev: dev, Size: sectors * 512, SSD: readTrim(filepath.Join(dir, "queue", "rotational")) == "0"}
		d.Model = strings.Join(strings.Fields(readTrim(filepath.Join(dir, "device", "model"))), " ")
		id := readTrim(filepath.Join(dir, "device", "wwid"))
		if id == "" {
			id = readTrim(filepath.Join(dir, "wwid"))
		}
		id = strings.Join(strings.Fields(id), " ")
		if id == "" {
			id = dev
		}
		d.ID = id
		out[dev] = d
	}
	return out
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// readCounters reads /sys/block/<dev>/stat. Sectors there are always 512 bytes.
func (m *DiskMonitor) readCounters(dev string, now time.Time) diskCounters {
	f := strings.Fields(readTrim(filepath.Join(m.sysRoot, dev, "stat")))
	if len(f) < 10 {
		return diskCounters{}
	}
	n := func(i int) uint64 { v, _ := strconv.ParseUint(f[i], 10, 64); return v }
	return diskCounters{
		ios:       n(0) + n(4),
		readB:     n(2) * 512,
		writeB:    n(6) * 512,
		busyMs:    n(9),
		timeMs:    now.UnixMilli(),
		available: true,
	}
}

// diskRates works out read and write bytes/s and busy % between two readings.
func diskRates(cur, prev diskCounters) (r, w, busy float64) {
	if !cur.available || !prev.available || cur.timeMs <= prev.timeMs {
		return 0, 0, 0
	}
	ms := float64(cur.timeMs - prev.timeMs)
	sec := ms / 1000
	r = counterRate(cur.readB, prev.readB, sec)
	w = counterRate(cur.writeB, prev.writeB, sec)
	if cur.busyMs >= prev.busyMs {
		busy = float64(cur.busyMs-prev.busyMs) / ms * 100
	}
	if busy > 100 {
		busy = 100
	}
	return r, w, busy
}

func (m *DiskMonitor) sample(now time.Time) {
	disks := m.listDisks()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disks = disks
	for dev := range m.prev {
		if _, ok := disks[dev]; !ok {
			delete(m.prev, dev)
			delete(m.live, dev)
		}
	}
	for dev := range disks {
		cur := m.readCounters(dev, now)
		r, w, b := diskRates(cur, m.prev[dev])
		m.prev[dev] = cur
		m.live[dev] = DiskInfo{Read: r, Write: w, Busy: b}
	}
}

func (m *DiskMonitor) appendHistory(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for dev, d := range m.disks {
		cur, ok := m.prev[dev]
		if !ok {
			continue
		}
		prev, had := m.histPrev[dev]
		m.histPrev[dev] = cur
		if !had {
			continue
		}
		r, w, b := diskRates(cur, prev)
		h := m.history[d.ID]
		if h == nil {
			h = &diskHistory{}
			m.history[d.ID] = h
		}
		h.Recent = append(h.Recent, DiskPoint{T: now.Unix(), R: uint64(r), W: uint64(w), B: roundTenth(b)})
	}
	for dev := range m.histPrev {
		if _, ok := m.disks[dev]; !ok {
			delete(m.histPrev, dev)
		}
	}
}

func roundTenth(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// compact moves points older than a day into 5-minute averages and drops
// what is older than a week.
func (h *diskHistory) compact(now int64) {
	cut := now - diskRecentAge
	i := 0
	for i < len(h.Recent) && h.Recent[i].T < cut {
		i++
	}
	if i > 0 {
		h.Old = append(h.Old, aggregateDiskPoints(h.Recent[:i])...)
		h.Recent = append([]DiskPoint(nil), h.Recent[i:]...)
	}
	oldest := now - diskMaxAge
	j := 0
	for j < len(h.Old) && h.Old[j].T < oldest {
		j++
	}
	if j > 0 {
		h.Old = append([]DiskPoint(nil), h.Old[j:]...)
	}
}

func aggregateDiskPoints(points []DiskPoint) []DiskPoint {
	var out []DiskPoint
	var r, w uint64
	var b float64
	var n int
	var bucket, last int64 = -1, 0
	flush := func() {
		if n > 0 {
			out = append(out, DiskPoint{T: last, R: r / uint64(n), W: w / uint64(n), B: roundTenth(b / float64(n))})
		}
		r, w, b, n = 0, 0, 0, 0
	}
	for _, p := range points {
		if k := p.T / diskOldBucket; k != bucket {
			flush()
			bucket = k
		}
		r += p.R
		w += p.W
		b += p.B
		n++
		last = p.T
	}
	flush()
	return out
}

// History returns the points of one disk since a time.
func (m *DiskMonitor) History(id string, since int64) []DiskPoint {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.history[id]
	out := []DiskPoint{}
	if h == nil {
		return out
	}
	for _, list := range [][]DiskPoint{h.Old, h.Recent} {
		for _, p := range list {
			if p.T >= since {
				out = append(out, p)
			}
		}
	}
	return out
}

func (m *DiskMonitor) save() {
	m.mu.Lock()
	now := time.Now().Unix()
	for id, h := range m.history {
		h.compact(now)
		if len(h.Recent) == 0 && len(h.Old) == 0 {
			delete(m.history, id)
		}
	}
	data, err := json.Marshal(m.history)
	m.mu.Unlock()
	if err != nil {
		return
	}
	if err := atomicWriteFile(diskHistoryPath, data, 0664); err != nil {
		log.Printf("Disks: save history: %v", err)
		return
	}
	_ = os.Chown(diskHistoryPath, 99, 100)
}

func (m *DiskMonitor) load() {
	data, err := os.ReadFile(diskHistoryPath)
	if err != nil {
		return
	}
	var h map[string]*diskHistory
	if err := json.Unmarshal(data, &h); err != nil {
		log.Printf("Disks: history file not readable, starting over: %v", err)
		return
	}
	for id, v := range h {
		if v != nil {
			m.history[id] = v
		}
	}
}

// ---- Unraid ----

// Wanted notes that someone looks at the disks, so the spin status is kept
// fresh. Without a viewer Unraid's file is only read for the names.
func (m *DiskMonitor) Wanted() {
	m.mu.Lock()
	m.wantedAt = time.Now()
	m.mu.Unlock()
}

func (m *DiskMonitor) maybeReadUnraid(ctx context.Context, now time.Time) {
	if m.app == nil || !m.app.unraid {
		return
	}
	m.mu.Lock()
	devs := make([]string, 0, len(m.disks))
	for dev := range m.disks {
		devs = append(devs, dev)
	}
	sort.Strings(devs)
	seen := strings.Join(devs, ",")
	changed := seen != m.devicesSeen
	viewed := now.Sub(m.wantedAt) < 30*time.Second
	stale := now.Sub(m.unraidAt) >= diskSpinMaxAge
	failedRecently := m.unraidErr != "" && now.Sub(m.unraidAt) < 5*time.Minute
	if m.reading || failedRecently && !changed || !(changed || viewed && stale) {
		m.mu.Unlock()
		return
	}
	m.reading = true
	m.devicesSeen = seen
	m.mu.Unlock()
	go m.refreshUnraid(ctx)
}

func (m *DiskMonitor) refreshUnraid(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	list, err := m.readUnraid(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reading = false
	m.unraidAt = time.Now()
	if err != nil {
		if m.unraidErr == "" {
			log.Printf("Disks: could not read Unraid's disk names: %v", err)
		}
		m.unraidErr = err.Error()
		return
	}
	m.unraidErr = ""
	m.unraid = list
	m.unraidIOs = map[string]uint64{}
	for dev, c := range m.prev {
		m.unraidIOs[dev] = c.ios
	}
}

// runUnraidHelper reads disks.ini with a short-lived container made from
// Constat's own image. It has no network and sees nothing but that file.
func (m *DiskMonitor) runUnraidHelper(ctx context.Context) ([]unraidDisk, error) {
	self := ""
	if m.app.updater != nil {
		self = m.app.updater.SelfID(ctx)
	}
	if self == "" {
		return nil, errors.New("this only works when Constat runs in a container")
	}
	me, err := m.app.docker.ContainerInspect(ctx, self)
	if err != nil {
		return nil, err
	}
	gone := container.RemoveOptions{Force: true}
	_ = m.app.docker.ContainerRemove(ctx, unraidDisksHelper, gone) // left by a crash
	c, err := m.app.docker.ContainerCreate(ctx, &container.Config{
		Image:       me.Image,
		User:        "0:0",
		Entrypoint:  []string{"/constat-ui", unraidDisksArg},
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		Labels:      map[string]string{"constat.helper": "disks"},
	}, &container.HostConfig{
		NetworkMode:    "none",
		ReadonlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		// A mount, not a bind: Docker would make a folder of a missing file.
		Mounts: []mount.Mount{{Type: mount.TypeBind, Source: unraidDisksHost, Target: unraidDisksPath, ReadOnly: true}},
	}, nil, nil, unraidDisksHelper)
	if err != nil {
		return nil, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = m.app.docker.ContainerRemove(ctx, c.ID, gone)
	}()
	done, failed := m.app.docker.ContainerWait(ctx, c.ID, container.WaitConditionNextExit)
	if err := m.app.docker.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		return nil, err
	}
	select {
	case err := <-failed:
		return nil, err
	case res := <-done:
		logs, err := m.app.docker.ContainerLogs(ctx, c.ID, container.LogsOptions{ShowStdout: true, ShowStderr: true})
		if err != nil {
			return nil, err
		}
		defer logs.Close()
		var stdout, stderr bytes.Buffer
		if _, err := stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(logs, 4<<20)); err != nil {
			return nil, err
		}
		if res.StatusCode != 0 {
			return nil, fmt.Errorf("the helper container failed: %s", strings.TrimSpace(stderr.String()))
		}
		var list []unraidDisk
		if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
			return nil, fmt.Errorf("the helper container gave an answer Constat cannot read: %w", err)
		}
		return list, nil
	}
}

// unraidDisksMain is the whole program when it runs as the helper.
func unraidDisksMain() int {
	f, err := os.Open(unraidDisksPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer f.Close()
	list, err := parseUnraidDisks(f)
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(list)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// parseUnraidDisks reads disks.ini and keeps the slots that have a device.
func parseUnraidDisks(r io.Reader) ([]unraidDisk, error) {
	var out []unraidDisk
	var cur map[string]string
	flush := func() {
		if cur == nil || cur["device"] == "" {
			return
		}
		d := unraidDisk{Name: cur["name"], Device: cur["device"], Type: cur["type"], Status: cur["status"], SpunDown: cur["spundown"] == "1", Temp: -1}
		d.Idx, _ = strconv.Atoi(cur["idx"])
		if t, err := strconv.Atoi(cur["temp"]); err == nil {
			d.Temp = t
		}
		out = append(out, d)
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			flush()
			cur = map[string]string{}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || cur == nil {
			continue
		}
		cur[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	flush()
	return out, sc.Err()
}

// ---- the page ----

var trailingDigits = regexp.MustCompile(`[0-9]+$`)

// unraidRank orders the kinds of slot when one device has two names, as the
// boot pool does (boot and flash).
func unraidRank(t string) int {
	switch t {
	case "Parity":
		return 0
	case "Data":
		return 1
	case "Cache":
		return 2
	case "Boot":
		return 3
	}
	return 4
}

// List gives the disks with their current load.
func (m *DiskMonitor) List() DisksReply {
	m.mu.Lock()
	defer m.mu.Unlock()
	rep := DisksReply{Disks: []DiskInfo{}, Unraid: m.app != nil && m.app.unraid, Problem: m.unraidErr}
	if !m.unraidAt.IsZero() && m.unraidErr == "" {
		rep.ReadAt = m.unraidAt.Unix()
	}
	byDev := map[string]unraidDisk{}
	for _, u := range m.unraid {
		if old, ok := byDev[u.Device]; !ok || unraidRank(u.Type) < unraidRank(old.Type) {
			byDev[u.Device] = u
		}
	}
	for dev, d := range m.disks {
		live := m.live[dev]
		info := DiskInfo{
			ID: d.ID, Dev: dev, Name: dev, Group: "other", Model: d.Model, Size: d.Size, SSD: d.SSD,
			Read: live.Read, Write: live.Write, Busy: live.Busy, Temp: -1, Order: 1000,
		}
		if u, ok := byDev[dev]; ok {
			info.Name, info.Assigned, info.Status = u.Name, true, u.Status
			info.Temp = u.Temp
			switch u.Type {
			case "Parity":
				info.Group, info.Order = "parity", u.Idx
			case "Data":
				info.Group, info.Order = "array", u.Idx
			case "Cache":
				info.Group, info.Pool = "pool", trailingDigits.ReplaceAllString(u.Name, "")
			default:
				info.Group = "boot"
			}
			if !d.SSD {
				info.Spin = "active"
				if u.SpunDown {
					// Spun down when Unraid looked; any I/O since means it spun up.
					if c, ok := m.prev[dev]; ok && c.ios == m.unraidIOs[dev] {
						info.Spin, info.Temp = "standby", -1
					}
				}
			}
		}
		rep.Disks = append(rep.Disks, info)
	}
	sort.Slice(rep.Disks, func(i, j int) bool {
		a, b := rep.Disks[i], rep.Disks[j]
		if a.Group != b.Group {
			return groupRank(a.Group) < groupRank(b.Group)
		}
		if a.Pool != b.Pool {
			return a.Pool < b.Pool
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return naturalLess(a.Name, b.Name)
	})
	return rep
}

func groupRank(g string) int {
	return map[string]int{"parity": 0, "array": 1, "pool": 2, "boot": 3, "other": 4}[g]
}

// naturalLess sorts cache before cache2 and sdb before sdaa.
func naturalLess(a, b string) bool {
	pa, pb := strings.TrimRight(a, "0123456789"), strings.TrimRight(b, "0123456789")
	if pa != pb {
		if len(pa) != len(pb) {
			return len(pa) < len(pb)
		}
		return pa < pb
	}
	na, _ := strconv.Atoi(a[len(pa):])
	nb, _ := strconv.Atoi(b[len(pb):])
	return na < nb
}

func (app *App) handleDisks(w http.ResponseWriter, r *http.Request) {
	if app.disks == nil || !app.disks.Enabled() {
		writeJSON(w, DisksReply{Disks: []DiskInfo{}, Off: true})
		return
	}
	app.disks.Wanted()
	writeJSON(w, app.disks.List())
}

func (app *App) handleDiskHistory(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if app.disks == nil || !app.disks.Enabled() {
		writeJSON(w, []DiskPoint{})
		return
	}
	writeJSON(w, app.disks.History(r.URL.Query().Get("id"), since))
}
