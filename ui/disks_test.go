package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sampleDisksINI = `["parity"]
idx="0"
name="parity"
device="sdl"
type="Parity"
spundown="1"
temp="*"
status="DISK_OK"
["disk1"]
idx="1"
name="disk1"
device="sdd"
type="Data"
spundown="0"
temp="35"
status="DISK_OK"
["disk2"]
idx="2"
name="disk2"
device=""
type="Data"
status="DISK_NP"
["boot"]
idx="30"
name="boot"
device="sdi"
type="Cache"
spundown="0"
temp="30"
["flash"]
idx="54"
name="flash"
device="sdi"
type="Boot"
["cache2"]
idx="32"
name="cache2"
device="nvme1n1"
type="Cache"
temp="40"
["cache"]
idx="31"
name="cache"
device="nvme0n1"
type="Cache"
temp="41"
`

func TestParseUnraidDisks(t *testing.T) {
	list, err := parseUnraidDisks(strings.NewReader(sampleDisksINI))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 6 {
		t.Fatalf("got %d disks, want 6 (empty slot left out): %+v", len(list), list)
	}
	p := list[0]
	if p.Name != "parity" || p.Device != "sdl" || p.Type != "Parity" || !p.SpunDown || p.Temp != -1 {
		t.Fatalf("parity = %+v", p)
	}
	if list[1].Temp != 35 || list[1].Idx != 1 || list[1].SpunDown {
		t.Fatalf("disk1 = %+v", list[1])
	}
}

// fakeSys makes a /sys/block with the given disks: name -> stat line.
func fakeSys(t *testing.T, disks map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for dev, stat := range disks {
		dir := filepath.Join(root, dev)
		for _, d := range []string{dir, filepath.Join(dir, "queue"), filepath.Join(dir, "device")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		rot := "1"
		if strings.HasPrefix(dev, "nvme") || dev == "sdi" {
			rot = "0"
		}
		write := func(p, s string) {
			if err := os.WriteFile(filepath.Join(dir, p), []byte(s+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("size", "1000")
		write("stat", stat)
		write("queue/rotational", rot)
		write("device/model", "Model  "+strings.ToUpper(dev)+"  ")
		write("device/wwid", "t10.ATA   Model   SERIAL-"+dev)
	}
	// Things that are not disks.
	for _, d := range []string{"loop0", "md1p1", "zram0", "sda1"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func statLine(reads, readSectors, writes, writeSectors, busyMs uint64) string {
	f := []uint64{reads, 0, readSectors, 0, writes, 0, writeSectors, 0, 0, busyMs, 0}
	parts := make([]string, len(f))
	for i, v := range f {
		parts[i] = strconvU(v)
	}
	return strings.Join(parts, " ")
}

func strconvU(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

func newTestDisks(t *testing.T, root string) *DiskMonitor {
	return &DiskMonitor{
		app:      &App{unraid: true},
		sysRoot:  root,
		disks:    map[string]sysDisk{},
		prev:     map[string]diskCounters{},
		live:     map[string]DiskInfo{},
		histPrev: map[string]diskCounters{},
		history:  map[string]*diskHistory{},
	}
}

func TestListDisksSkipsNonDisks(t *testing.T) {
	root := fakeSys(t, map[string]string{"sda": statLine(0, 0, 0, 0, 0), "nvme0n1": statLine(0, 0, 0, 0, 0)})
	m := newTestDisks(t, root)
	got := m.listDisks()
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	d := got["sda"]
	if d.Model != "Model SDA" || d.ID != "t10.ATA Model SERIAL-sda" || d.Size != 512000 || d.SSD {
		t.Fatalf("sda = %+v", d)
	}
	if !got["nvme0n1"].SSD {
		t.Fatal("nvme should be an SSD")
	}
}

func TestDiskRates(t *testing.T) {
	prev := diskCounters{readB: 0, writeB: 0, busyMs: 1000, timeMs: 10_000, available: true}
	cur := diskCounters{readB: 10 << 20, writeB: 5 << 20, busyMs: 3500, timeMs: 15_000, available: true}
	r, w, b := diskRates(cur, prev)
	if r != 2<<20 || w != 1<<20 || b != 50 {
		t.Fatalf("r=%v w=%v b=%v", r, w, b)
	}
	// Counters that went back (a disk reattached) give nothing, not a spike.
	r, _, b = diskRates(diskCounters{readB: 1, busyMs: 1, timeMs: 20_000, available: true}, cur)
	if r != 0 || b != 0 {
		t.Fatalf("after reset r=%v b=%v", r, b)
	}
	// Busy is capped at 100 %.
	_, _, b = diskRates(diskCounters{busyMs: 9000, timeMs: 12_000, available: true}, diskCounters{timeMs: 10_000, available: true})
	if b != 100 {
		t.Fatalf("busy %v", b)
	}
}

func TestDiskSampleAndHistory(t *testing.T) {
	root := fakeSys(t, map[string]string{"sdd": statLine(0, 0, 0, 0, 0)})
	m := newTestDisks(t, root)
	t0 := time.Unix(1_000_000, 0)
	m.sample(t0)
	m.appendHistory(t0)
	// 30 s later: 60 MiB read, 30 MiB written, busy 15 s.
	os.WriteFile(filepath.Join(root, "sdd", "stat"), []byte(statLine(100, 60<<20/512, 50, 30<<20/512, 15000)), 0o644)
	t1 := t0.Add(30 * time.Second)
	m.sample(t1)
	m.appendHistory(t1)
	rep := m.List()
	if len(rep.Disks) != 1 || rep.Disks[0].Read != 2<<20 || rep.Disks[0].Busy != 50 {
		t.Fatalf("live = %+v", rep.Disks)
	}
	h := m.History("t10.ATA Model SERIAL-sdd", 0)
	if len(h) != 1 || h[0].R != 2<<20 || h[0].W != 1<<20 || h[0].B != 50 || h[0].T != t1.Unix() {
		t.Fatalf("history = %+v", h)
	}
}

func TestDiskHistoryCompact(t *testing.T) {
	now := int64(10 * 24 * 3600)
	h := &diskHistory{}
	// Two points in one 5-minute bucket two days ago, one 8 days ago, one now.
	base := (now - 2*24*3600) / diskOldBucket * diskOldBucket
	h.Old = []DiskPoint{{T: now - 8*24*3600, R: 1}}
	h.Recent = []DiskPoint{{T: base + 10, R: 100, B: 10}, {T: base + 40, R: 300, B: 20}, {T: now, R: 5}}
	h.compact(now)
	if len(h.Old) != 1 || h.Old[0].R != 200 || h.Old[0].B != 15 || h.Old[0].T != base+40 {
		t.Fatalf("old = %+v", h.Old)
	}
	if len(h.Recent) != 1 || h.Recent[0].T != now {
		t.Fatalf("recent = %+v", h.Recent)
	}
}

func TestDiskListUnraidNamesAndSpin(t *testing.T) {
	zero := statLine(0, 0, 0, 0, 0)
	root := fakeSys(t, map[string]string{"sdl": zero, "sdd": zero, "sdi": zero, "nvme0n1": zero, "nvme1n1": zero, "sdb": zero})
	m := newTestDisks(t, root)
	list, _ := parseUnraidDisks(strings.NewReader(sampleDisksINI))
	m.readUnraid = func(context.Context) ([]unraidDisk, error) { return list, nil }
	now := time.Now()
	m.sample(now)
	m.maybeReadUnraid(context.Background(), now) // new device list: read the names
	waitUnraid(t, m)

	rep := m.List()
	var names []string
	for _, d := range rep.Disks {
		names = append(names, d.Group+":"+d.Name)
	}
	want := "parity:parity array:disk1 pool:boot pool:cache pool:cache2 other:sdb"
	if strings.Join(names, " ") != want {
		t.Fatalf("order\n got %s\nwant %s", strings.Join(names, " "), want)
	}
	byName := map[string]DiskInfo{}
	for _, d := range rep.Disks {
		byName[d.Name] = d
	}
	if p := byName["parity"]; p.Spin != "standby" || p.Temp != -1 {
		t.Fatalf("parity = %+v", p)
	}
	if d := byName["disk1"]; d.Spin != "active" || d.Temp != 35 {
		t.Fatalf("disk1 = %+v", d)
	}
	if d := byName["cache"]; d.Spin != "" || d.Pool != "cache" || byName["cache2"].Pool != "cache" {
		t.Fatalf("ssd pool = %+v / %+v", d, byName["cache2"])
	}
	if d := byName["sdb"]; d.Assigned || d.Spin != "" {
		t.Fatalf("unassigned = %+v", d)
	}
	if rep.ReadAt == 0 {
		t.Fatal("ReadAt not set")
	}

	// I/O on the parity disk after Unraid looked: it has spun up.
	os.WriteFile(filepath.Join(root, "sdl", "stat"), []byte(statLine(1, 8, 0, 0, 10)), 0o644)
	m.sample(now.Add(5 * time.Second))
	for _, d := range m.List().Disks {
		if d.Name == "parity" && d.Spin != "active" {
			t.Fatalf("parity after I/O = %+v", d)
		}
	}
}

func waitUnraid(t *testing.T, m *DiskMonitor) {
	t.Helper()
	for i := 0; i < 200; i++ {
		m.mu.Lock()
		busy := m.reading
		m.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Unraid read did not finish")
}

func TestDiskUnraidReadOnlyWhenNeeded(t *testing.T) {
	root := fakeSys(t, map[string]string{"sdd": statLine(0, 0, 0, 0, 0)})
	m := newTestDisks(t, root)
	reads := 0
	m.readUnraid = func(context.Context) ([]unraidDisk, error) { reads++; return nil, nil }
	ctx := context.Background()
	now := time.Now()
	m.sample(now)
	m.maybeReadUnraid(ctx, now)
	waitUnraid(t, m)
	if reads != 1 {
		t.Fatalf("first read: %d", reads)
	}
	// Nobody looks: no more reads, however old the status gets.
	m.maybeReadUnraid(ctx, now.Add(10*time.Minute))
	waitUnraid(t, m)
	if reads != 1 {
		t.Fatalf("read without a viewer: %d", reads)
	}
	// Someone looks: read again once it is a minute old, not before.
	m.Wanted()
	m.maybeReadUnraid(ctx, time.Now())
	waitUnraid(t, m)
	if reads != 1 {
		t.Fatalf("read while fresh: %d", reads)
	}
	m.mu.Lock()
	m.unraidAt = time.Now().Add(-2 * time.Minute)
	m.mu.Unlock()
	m.maybeReadUnraid(ctx, time.Now())
	waitUnraid(t, m)
	if reads != 2 {
		t.Fatalf("read while viewed and stale: %d", reads)
	}
	// Not on Unraid: never.
	m.app.unraid = false
	m.mu.Lock()
	m.devicesSeen = ""
	m.mu.Unlock()
	m.maybeReadUnraid(ctx, time.Now())
	if reads != 2 {
		t.Fatalf("read off Unraid: %d", reads)
	}
}

func TestDiskUnraidFailureWaits(t *testing.T) {
	root := fakeSys(t, map[string]string{"sdd": statLine(0, 0, 0, 0, 0)})
	m := newTestDisks(t, root)
	reads := 0
	m.readUnraid = func(context.Context) ([]unraidDisk, error) { reads++; return nil, errors.New("no such file") }
	ctx := context.Background()
	m.sample(time.Now())
	m.maybeReadUnraid(ctx, time.Now())
	waitUnraid(t, m)
	m.Wanted()
	m.mu.Lock()
	m.unraidAt = time.Now().Add(-2 * time.Minute)
	m.mu.Unlock()
	m.maybeReadUnraid(ctx, time.Now())
	waitUnraid(t, m)
	if reads != 1 {
		t.Fatalf("retried within 5 minutes: %d", reads)
	}
	rep := m.List()
	if rep.Problem != "no such file" || rep.ReadAt != 0 || rep.Disks[0].Name != "sdd" {
		t.Fatalf("reply = %+v", rep)
	}
}

func TestNaturalLess(t *testing.T) {
	cases := [][2]string{{"cache", "cache2"}, {"cache2", "cache10"}, {"sdb", "sdaa"}, {"disk2", "disk10"}}
	for _, c := range cases {
		if !naturalLess(c[0], c[1]) || naturalLess(c[1], c[0]) {
			t.Errorf("%s < %s failed", c[0], c[1])
		}
	}
}

func TestDiskTurnedOff(t *testing.T) {
	root := fakeSys(t, map[string]string{"sdd": statLine(10, 100, 10, 100, 50)})
	m := newTestDisks(t, root)
	m.app.disks = m
	now := time.Now()
	m.sample(now)
	m.appendHistory(now)

	m.SetEnabled(false)
	if m.Enabled() {
		t.Fatal("still on")
	}
	rec := httptest.NewRecorder()
	m.app.handleDisks(rec, httptest.NewRequest("GET", "/api/disks", nil))
	var reply DisksReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if !reply.Off || len(reply.Disks) != 0 {
		t.Fatalf("reply while off: %+v", reply)
	}
	m.mu.Lock()
	viewed := !m.wantedAt.IsZero()
	m.mu.Unlock()
	if viewed {
		t.Fatal("a request while off counted as a viewer")
	}

	// Back on: counters start afresh, and the Unraid names are read again.
	m.SetEnabled(true)
	m.mu.Lock()
	fresh := len(m.prev) == 0 && len(m.histPrev) == 0 && m.devicesSeen == ""
	m.mu.Unlock()
	if !fresh {
		t.Fatal("counters kept across off and on")
	}
	reads := 0
	m.readUnraid = func(context.Context) ([]unraidDisk, error) { reads++; return nil, nil }
	m.sample(time.Now())
	m.maybeReadUnraid(context.Background(), time.Now())
	waitUnraid(t, m)
	if reads != 1 {
		t.Fatalf("Unraid reads after turning on: %d", reads)
	}
}
