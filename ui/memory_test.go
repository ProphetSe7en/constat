package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
)

const gib = 1 << 30

func TestMemBreakdownCgroupV2(t *testing.T) {
	// Shaped like a libtorrent 2 client: little process memory, a lot of
	// page tables, mostly inactive file cache.
	st := &container.StatsResponse{MemoryStats: container.MemoryStats{
		Usage: 59 * gib / 10,
		Stats: map[string]uint64{"anon": 15 * gib / 10, "shmem": 0, "file": 166 * gib / 100, "active_file": 9 * gib / 100, "inactive_file": 157 * gib / 100},
	}}
	p := memBreakdown(st)
	if p.process != 15*gib/10 {
		t.Fatalf("process %d", p.process)
	}
	if p.total != st.MemoryStats.Usage-157*gib/100 {
		t.Fatalf("total %d", p.total)
	}
	if want := st.MemoryStats.Usage - 15*gib/10 - 166*gib/100; p.kernel != want {
		t.Fatalf("kernel %d want %d", p.kernel, want)
	}
	if p.cache != 9*gib/100 {
		t.Fatalf("cache %d", p.cache)
	}
}

func TestMemBreakdownCgroupV1AndUnknown(t *testing.T) {
	v1 := memBreakdown(&container.StatsResponse{MemoryStats: container.MemoryStats{
		Usage: 3 * gib, Stats: map[string]uint64{"rss": gib, "shmem": gib / 4, "inactive_file": gib},
	}})
	if v1.process != gib+gib/4 || v1.total != 2*gib {
		t.Fatalf("v1 %+v", v1)
	}
	none := memBreakdown(&container.StatsResponse{MemoryStats: container.MemoryStats{Usage: gib}})
	if none.process != gib || none.total != gib {
		t.Fatalf("no stats %+v", none)
	}
}

func TestMemoryWatchEntryMetricRoundTrip(t *testing.T) {
	entries := []MemoryWatchEntry{
		{Name: "old", Limit: "2g", Action: "warn"},
		{Name: "timed", Limit: "30g", Action: "restart", Duration: "600", MaxTriggers: "3", MaxWindow: "24h"},
		{Name: "proc", Limit: "8g", Action: "restart", Metric: "process"},
	}
	lines := buildMemoryWatchBlock(entries)
	want := []string{"MEMORY_WATCH=(", `    "old:2g:warn"`, `    "timed:30g:restart:600:3:24h"`, `    "proc:8g:restart::::process"`, ")"}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("block %q", lines)
	}
	for i, l := range lines[1 : len(lines)-1] {
		got := parseMemoryWatchEntry(l)
		if got == nil || !reflect.DeepEqual(*got, entries[i]) {
			t.Fatalf("round trip %d: %+v", i, got)
		}
	}
}

func TestWriteMemFile(t *testing.T) {
	old := memUsagePath
	memUsagePath = filepath.Join(t.TempDir(), "mem.tsv")
	t.Cleanup(func() { memUsagePath = old })
	sc := &StatsCollector{
		latest: map[string]*ContainerLive{
			"qbit": {Memory: 15 * gib / 10, MemoryTotal: 43 * gib / 10},
			"gone": {Memory: 1, MemoryTotal: 2},
		},
		meta: map[string]*containerMeta{"gone": {State: "exited"}},
	}
	sc.writeMemFile()
	data, err := os.ReadFile(memUsagePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != "qbit\t4617089843\t1610612736" {
		t.Fatalf("file %q", got)
	}
}

func TestAggregateKeepsPeakTotal(t *testing.T) {
	pts := []StatPoint{
		{Time: 0, Memory: 1, MemTot: 5},
		{Time: 30, Memory: 2, MemTot: 4},
	}
	got := aggregatePoints(pts)
	if len(got) != 1 || got[0].Memory != 2 || got[0].MemTot != 5 {
		t.Fatalf("got %+v", got)
	}
}

func TestBlkioTotals(t *testing.T) {
	var s container.StatsResponse
	s.BlkioStats.IoServiceBytesRecursive = []container.BlkioStatEntry{
		{Major: 259, Minor: 1, Op: "read", Value: 100},
		{Major: 259, Minor: 1, Op: "write", Value: 40},
		{Major: 7, Minor: 0, Op: "read", Value: 5},
		{Major: 8, Minor: 0, Op: "Read", Value: 10},
		{Major: 8, Minor: 0, Op: "Write", Value: 2},
		{Major: 8, Minor: 0, Op: "Total", Value: 12},
	}
	r, w := blkioTotals(&s)
	if r != 115 || w != 42 {
		t.Fatalf("got read %d write %d, want 115 and 42", r, w)
	}
}

func TestCounterRate(t *testing.T) {
	if got := counterRate(3000, 1000, 2); got != 1000 {
		t.Fatalf("rate = %v, want 1000", got)
	}
	if got := counterRate(10, 1000, 2); got != 0 {
		t.Fatalf("counter went back, rate = %v, want 0", got)
	}
}

func TestAggregateAveragesDiskRates(t *testing.T) {
	pts := []StatPoint{{Time: 600, DiskR: 100, DiskW: 10}, {Time: 630, DiskR: 300, DiskW: 30}}
	out := aggregatePoints(pts)
	if len(out) != 1 || out[0].DiskR != 200 || out[0].DiskW != 20 {
		t.Fatalf("aggregate = %+v", out)
	}
}

// A history point stores the disk rate averaged over the whole interval
// since the previous point, not the live rate of the last stats sample.
func TestHistoryDiskRateIsIntervalAverage(t *testing.T) {
	sc := &StatsCollector{
		latest:   map[string]*ContainerLive{"app": {DiskWriteRate: 50e6}},
		history:  map[string]*statsRingBuffer{},
		prevNet:  map[string]netSnapshot{"app": {timeMs: 1000, blkWrite: 0}},
		histDisk: map[string]netSnapshot{},
	}
	sc.appendHistory() // first point: no baseline yet, live rate
	sc.prevNet["app"] = netSnapshot{timeMs: 31000, blkWrite: 300e6}
	sc.appendHistory()
	pts := sc.history["app"].all()
	if len(pts) != 2 || pts[0].DiskW != 50e6 || pts[1].DiskW != 10e6 {
		t.Fatalf("points %+v, want 50e6 then 10e6", pts)
	}
}

func TestSmoothRate(t *testing.T) {
	// One 1 s burst of 20 MB/s, then quiet: the value rises, then decays.
	v := smoothRate(0, 20e6, 1)
	if v < 0.9e6 || v > 1.1e6 {
		t.Fatalf("after burst %v, want about 1e6", v)
	}
	for i := 0; i < 20; i++ {
		v = smoothRate(v, 0, 1)
	}
	if v < 0.3e6 || v > 0.45e6 {
		t.Fatalf("after 20 s quiet %v, want about 1/e of the burst value", v)
	}
	if got := smoothRate(0.5, 0, 1); got != 0 {
		t.Fatalf("tiny value should settle to 0, got %v", got)
	}
}

func TestLabelKeysSortedNamesOnly(t *testing.T) {
	got := labelKeys(map[string]string{"heal": "true", "constat.restart": "true", "traefik.http.middlewares.auth.basicauth.users": "admin:$apr1$x"})
	want := []string{"constat.restart", "heal", "traefik.http.middlewares.auth.basicauth.users"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("keys %q", got)
	}
	if labelKeys(nil) != nil {
		t.Fatal("no labels should give nil")
	}
}
