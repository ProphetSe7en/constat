package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// --- fake Docker ---

type fakeSeqCtr struct {
	running bool
	health  string // "" = no healthcheck
}

type fakeSeqDocker struct {
	mu           sync.Mutex
	ctrs         map[string]*fakeSeqCtr
	calls        []string // "start:name" / "stop:name", in call order
	startErr     map[string]error
	stopTimeouts map[string]int
	gates        map[string]chan struct{} // ContainerStart blocks until closed
	failTimes    map[string]int           // ContainerStart fails this many times, then works
}

func newFakeSeqDocker(running bool, names ...string) *fakeSeqDocker {
	f := &fakeSeqDocker{ctrs: map[string]*fakeSeqCtr{}, startErr: map[string]error{}, stopTimeouts: map[string]int{}, gates: map[string]chan struct{}{}, failTimes: map[string]int{}}
	for _, n := range names {
		f.ctrs[n] = &fakeSeqCtr{running: running}
	}
	return f
}

func fakeName(id string) string { return strings.TrimPrefix(id, "id-") }

func (f *fakeSeqDocker) ContainerList(ctx context.Context, _ container.ListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []container.Summary
	for n := range f.ctrs {
		state := "exited"
		if f.ctrs[n].running {
			state = "running"
		}
		out = append(out, container.Summary{ID: "id-" + n, Names: []string{"/" + n}, State: state})
	}
	return out, nil
}

func (f *fakeSeqDocker) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.ctrs[fakeName(id)]
	if !ok {
		return container.InspectResponse{}, errors.New("no such container")
	}
	st := &container.State{Running: c.running}
	if c.health != "" {
		st.Health = &container.Health{Status: c.health}
	}
	return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{State: st}}, nil
}

func (f *fakeSeqDocker) ContainerStart(ctx context.Context, id string, _ container.StartOptions) error {
	n := fakeName(id)
	f.mu.Lock()
	gate := f.gates[n]
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "start:"+n)
	if err := f.startErr[n]; err != nil {
		return err
	}
	if f.failTimes[n] > 0 {
		f.failTimes[n]--
		return errors.New("not yet")
	}
	f.ctrs[n].running = true
	return nil
}

func (f *fakeSeqDocker) ContainerStop(ctx context.Context, id string, opts container.StopOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := fakeName(id)
	f.calls = append(f.calls, "stop:"+n)
	if opts.Timeout != nil {
		f.stopTimeouts[n] = *opts.Timeout
	}
	f.ctrs[n].running = false
	return nil
}

func (f *fakeSeqDocker) callIndex(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if c == call {
			return i
		}
	}
	return -1
}

// --- helpers ---

// withTempSequencesPath points the executor's file at a temp dir for one test.
func withTempSequencesPath(t *testing.T) string {
	t.Helper()
	old := sequencesPath
	p := filepath.Join(t.TempDir(), "sequences.json")
	sequencesPath = p
	t.Cleanup(func() { sequencesPath = old })
	return p
}

func newTestExecutor(t *testing.T, d seqDocker) *SequenceExecutor {
	t.Helper()
	withTempSequencesPath(t)
	se := newSequenceExecutor(d)
	t.Cleanup(se.Close)
	return se
}

func stage(items ...StageItem) Stage { return Stage{Items: items} }

func item(name string) StageItem { return StageItem{Container: name, Ready: readyStarted} }

func critical(name string) StageItem {
	return StageItem{Container: name, Ready: readyStarted, Critical: true}
}

func mustCreate(t *testing.T, se *SequenceExecutor, stages ...Stage) Sequence {
	t.Helper()
	seq, err := se.Create(Sequence{Name: "Test", Stages: stages})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return seq
}

// waitDone waits for the current run to leave "running" and returns it.
func waitDone(t *testing.T, se *SequenceExecutor) SeqExecution {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ex := se.GetExecution(); ex != nil && ex.Status != "running" {
			return *ex
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("run did not finish")
	return SeqExecution{}
}

func stepStatus(ex SeqExecution, name string) string {
	for _, s := range ex.Steps {
		if s.Container == name {
			return s.Status
		}
	}
	return ""
}

// --- model and migration ---

func TestStagesFromSteps(t *testing.T) {
	steps := []SeqStep{
		{Container: "proxy", Required: true, WaitHealthy: true},
		{Container: "a"},
		{Container: "b", WaitHealthy: true}, // ignored by v1 on a non-Required step
		{Container: "gate", Required: true, DelaySeconds: 30},
		{Container: "c", SkipRequired: true},
		{Container: "d"},
	}
	got := stagesFromSteps(steps)
	want := []Stage{
		stage(StageItem{Container: "proxy", Ready: readyHealthy, Critical: true}),
		stage(item("a"), item("b"), StageItem{Container: "gate", Ready: readyStarted, ExtraWaitSeconds: 30, Critical: true}),
		stage(StageItem{Container: "c", Ready: readyStarted, RunAnyway: true}, item("d")),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stages:\n got %+v\nwant %+v", got, want)
	}
}

func TestValidateStages(t *testing.T) {
	seq := Sequence{Name: "x", Stages: []Stage{
		stage(),
		stage(StageItem{Container: " a ", RunAnyway: true}),
		stage(),
		stage(StageItem{Container: "b", RunAnyway: true}),
	}}
	normalizeStages(&seq)
	if err := validateStages(&seq); err != nil {
		t.Fatal(err)
	}
	if len(seq.Stages) != 2 {
		t.Fatalf("empty stages not dropped: %d", len(seq.Stages))
	}
	first := seq.Stages[0].Items[0]
	if first.Container != "a" || first.Ready != readyStarted || first.RunAnyway {
		t.Fatalf("first item not normalised: %+v", first)
	}
	if !seq.Stages[1].Items[0].RunAnyway {
		t.Fatal("runAnyway cleared outside the first stage")
	}

	dup := Sequence{Stages: []Stage{stage(item("a")), stage(item("a"))}}
	if err := validateStages(&dup); err == nil {
		t.Fatal("duplicate container accepted")
	}
	bad := Sequence{Stages: []Stage{stage(StageItem{Container: "a", Ready: "soon"})}}
	if err := validateStages(&bad); err == nil {
		t.Fatal("bad ready value accepted")
	}
	long := Sequence{Stages: []Stage{stage(StageItem{Container: "a", StopTimeoutSeconds: 601})}}
	if err := validateStages(&long); err == nil {
		t.Fatal("stop timeout over the limit accepted")
	}
	none := Sequence{Stages: []Stage{stage()}}
	if err := validateStages(&none); err == nil {
		t.Fatal("sequence without items accepted")
	}
}

func TestStepsInBodyWinOverStages(t *testing.T) {
	// The v1 UI may send steps while a stale stages field rides along.
	seq := Sequence{
		Stages: []Stage{stage(item("old"))},
		Steps:  []SeqStep{{Container: "new", Required: true}},
	}
	normalizeStages(&seq)
	if seq.Steps != nil || seq.SchemaVersion != sequenceSchemaVersion {
		t.Fatalf("steps not cleared or version not set: %+v", seq)
	}
	if seq.Stages[0].Items[0].Container != "new" {
		t.Fatalf("steps did not win: %+v", seq.Stages)
	}
}

func TestLoadMigratesV1File(t *testing.T) {
	p := withTempSequencesPath(t)
	v1 := `{"sequences":[{"id":"web","name":"Web","steps":[` +
		`{"container":"db","required":true,"waitHealthy":true},` +
		`{"container":"app","required":false,"waitHealthy":false,"delaySeconds":10}],` +
		`"onRequiredFailure":"stop"}]}`
	if err := os.WriteFile(p, []byte(v1), 0600); err != nil {
		t.Fatal(err)
	}

	se := newSequenceExecutor(newFakeSeqDocker(false))
	list := se.List()
	if len(list) != 1 || len(list[0].Stages) != 2 || list[0].Steps != nil {
		t.Fatalf("not migrated: %+v", list)
	}
	if !list[0].Stages[0].Items[0].Critical || list[0].Stages[0].Items[0].Ready != readyHealthy {
		t.Fatalf("critical/ready lost: %+v", list[0].Stages[0])
	}
	if list[0].Stages[1].Items[0].ExtraWaitSeconds != 10 {
		t.Fatalf("delay lost: %+v", list[0].Stages[1])
	}
	se.Close()

	bak, err := os.ReadFile(p + ".v1.bak")
	if err != nil || string(bak) != v1 {
		t.Fatalf("v1 backup missing or changed: %v", err)
	}
	data, _ := os.ReadFile(p)
	var file struct {
		Sequences []map[string]any `json:"sequences"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	s := file.Sequences[0]
	if _, has := s["steps"]; has {
		t.Fatal("steps still written to disk")
	}
	if s["schemaVersion"] != float64(2) || s["stages"] == nil || s["onRequiredFailure"] != "stop" {
		t.Fatalf("saved file wrong: %v", s)
	}

	// A second load of the v2 file migrates nothing and keeps the backup.
	if err := os.WriteFile(p+".v1.bak", []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	se2 := newSequenceExecutor(newFakeSeqDocker(false))
	se2.Close()
	if bak, _ := os.ReadFile(p + ".v1.bak"); string(bak) != "keep" {
		t.Fatal("backup overwritten on a v2 load")
	}
}

// --- execution ---

func TestStartRunsStagesInOrder(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b", "c", "d", "e")
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(item("a"), item("b")), stage(critical("c")), stage(item("d"), item("e")))

	if err := se.StartSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "complete" {
		t.Fatalf("status %s: %s", ex.Status, ex.Error)
	}
	a, b, c := d.callIndex("start:a"), d.callIndex("start:b"), d.callIndex("start:c")
	dd, e := d.callIndex("start:d"), d.callIndex("start:e")
	if a < 0 || b < 0 || c < 0 || dd < 0 || e < 0 {
		t.Fatalf("not all started: %v", d.calls)
	}
	if c < a || c < b || dd < c || e < c {
		t.Fatalf("stage order broken: %v", d.calls)
	}
}

func TestStopRunsStagesInReverse(t *testing.T) {
	// Regression: v1 put a Required step in the same parallel group as its
	// dependents when stopping, so the server stopped together with its
	// clients. Every later stage must be stopped first.
	d := newFakeSeqDocker(true, "server", "x", "y", "z")
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(critical("server")), stage(item("x"), item("y"), item("z")))

	if err := se.StopSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "complete" {
		t.Fatalf("status %s: %s", ex.Status, ex.Error)
	}
	srv := d.callIndex("stop:server")
	for _, n := range []string{"x", "y", "z"} {
		if i := d.callIndex("stop:" + n); i < 0 || i > srv {
			t.Fatalf("%s not stopped before server: %v", n, d.calls)
		}
	}
	ex := se.GetExecution()
	if ex.Steps[len(ex.Steps)-1].Container != "server" || ex.Steps[len(ex.Steps)-1].Stage != 0 {
		t.Fatalf("stop step list not in stop order: %+v", ex.Steps)
	}
}

func TestCriticalFailureSkipsLaterStages(t *testing.T) {
	d := newFakeSeqDocker(false, "gate", "dep", "indep")
	d.startErr["gate"] = errors.New("boom")
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(critical("gate")),
		stage(item("dep"), StageItem{Container: "indep", Ready: readyStarted, RunAnyway: true}))

	if err := se.StartSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	ex := waitDone(t, se)
	if ex.Status != "failed" || !strings.Contains(ex.Error, "gate") {
		t.Fatalf("want failed on gate, got %s: %s", ex.Status, ex.Error)
	}
	if d.callIndex("start:dep") >= 0 {
		t.Fatal("dependent started after a critical failure")
	}
	if d.callIndex("start:indep") < 0 {
		t.Fatal("run-anyway item not started")
	}
	if stepStatus(ex, "dep") != "skipped" || stepStatus(ex, "indep") != "done" {
		t.Fatalf("step states wrong: %+v", ex.Steps)
	}
}

func TestNonCriticalFailureKeepsGoing(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.startErr["a"] = errors.New("boom")
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(item("a")), stage(item("b")))

	if err := se.StartSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	ex := waitDone(t, se)
	if ex.Status != "complete" || d.callIndex("start:b") < 0 || stepStatus(ex, "a") != "failed" {
		t.Fatalf("status %s, calls %v, steps %+v", ex.Status, d.calls, ex.Steps)
	}
}

func TestStopTimeoutPerItem(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "app")
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(StageItem{Container: "db", StopTimeoutSeconds: 45}), stage(item("app")))

	if err := se.StopSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	waitDone(t, se)
	if d.stopTimeouts["db"] != 45 || d.stopTimeouts["app"] != defaultStopTimeout {
		t.Fatalf("stop timeouts: %v", d.stopTimeouts)
	}
}

func TestCascadeStopOnlyTouchesLaterStages(t *testing.T) {
	d := newFakeSeqDocker(true, "before", "gate", "sibling", "dep", "indep", "last")
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se,
		stage(item("before")),
		stage(item("sibling"), critical("gate")),
		stage(item("dep"), StageItem{Container: "indep", Ready: readyStarted, RunAnyway: true}),
		stage(item("last")))

	if err := se.CascadeFromRequired(seq.ID, "gate", "stop"); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "complete" {
		t.Fatalf("status %s: %s", ex.Status, ex.Error)
	}
	for _, n := range []string{"before", "gate", "sibling", "indep"} {
		if d.callIndex("stop:"+n) >= 0 {
			t.Fatalf("%s stopped by the cascade: %v", n, d.calls)
		}
	}
	if d.callIndex("stop:last") < 0 || d.callIndex("stop:dep") < 0 || d.callIndex("stop:last") > d.callIndex("stop:dep") {
		t.Fatalf("dependents not stopped last stage first: %v", d.calls)
	}
	if err := se.CascadeFromRequired(seq.ID, "sibling", "stop"); err == nil {
		t.Fatal("cascade accepted a non-critical trigger")
	}
}

func TestTriggerHelpersUseCriticalItems(t *testing.T) {
	d := newFakeSeqDocker(true)
	se := newTestExecutor(t, d)
	delay := 5
	if _, err := se.Create(Sequence{Name: "T", OnRequiredFailure: "stop", OnRequiredFailureDelaySeconds: &delay,
		Stages: []Stage{stage(critical("gate"), item("other")), stage(item("dep"))}}); err != nil {
		t.Fatal(err)
	}
	if !se.hasRequiredMatch("gate") || se.hasRequiredMatch("other") || se.hasRequiredMatch("dep") {
		t.Fatal("hasRequiredMatch does not follow Critical")
	}
	if got := se.failureDebounceFor("gate"); got != 5*time.Second {
		t.Fatalf("debounce %v", got)
	}
}

func TestAbortDuringLastStageIsAborted(t *testing.T) {
	// Regression: an abort while the last stage was running used to end
	// the stage loop without the top-of-stage check, and the run was
	// reported as complete.
	d := newFakeSeqDocker(false, "slow")
	d.ctrs["slow"].health = "starting" // never becomes healthy
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(StageItem{Container: "slow", Ready: readyHealthy}))

	if err := se.StartSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := se.AbortExecution(""); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "aborted" {
		t.Fatalf("want aborted, got %s", ex.Status)
	}
}

// --- queue ---

// waitIdle waits until nothing runs and the queue is empty.
func waitIdle(t *testing.T, se *SequenceExecutor) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ex := se.GetExecution()
		if (ex == nil || ex.Status != "running") && len(se.Queue()) == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("queue did not drain")
}

func createNamed(t *testing.T, se *SequenceExecutor, name string, stages ...Stage) Sequence {
	t.Helper()
	seq, err := se.Create(Sequence{Name: name, Stages: stages})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return seq
}

func TestQueueRunsInOrderAfterCurrent(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b", "c")
	d.ctrs["c"].running = true
	gate := make(chan struct{})
	d.gates["a"] = gate
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	B := createNamed(t, se, "B", stage(item("b")))
	C := createNamed(t, se, "C", stage(item("c")))

	if q, err := se.RunOrQueue(A.ID, "start"); err != nil || q {
		t.Fatalf("first run: queued=%v err=%v", q, err)
	}
	if q, err := se.RunOrQueue(B.ID, "start"); err != nil || !q {
		t.Fatalf("second run should queue: queued=%v err=%v", q, err)
	}
	if q, err := se.RunOrQueue(C.ID, "stop"); err != nil || !q {
		t.Fatalf("third run should queue: queued=%v err=%v", q, err)
	}
	if _, err := se.RunOrQueue(B.ID, "start"); !errors.Is(err, ErrAlreadyQueued) {
		t.Fatalf("duplicate: want ErrAlreadyQueued, got %v", err)
	}
	if err := se.StartSequence(B.ID); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("StartSequence must not queue: %v", err)
	}
	if got := len(se.Queue()); got != 2 {
		t.Fatalf("queue length %d, want 2", got)
	}
	close(gate)
	waitIdle(t, se)
	sa, sb, sc := d.callIndex("start:a"), d.callIndex("start:b"), d.callIndex("stop:c")
	if sa < 0 || sb < 0 || sc < 0 || !(sa < sb && sb < sc) {
		t.Fatalf("queue order broken: %v", d.calls)
	}
}

func TestAbortEmptiesQueue(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.gates["a"] = make(chan struct{})
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	B := createNamed(t, se, "B", stage(item("b")))
	se.RunOrQueue(A.ID, "start")
	se.RunOrQueue(B.ID, "start")
	if err := se.AbortExecution(""); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "aborted" {
		t.Fatalf("status %s", ex.Status)
	}
	time.Sleep(50 * time.Millisecond)
	if len(se.Queue()) != 0 || d.callIndex("start:b") >= 0 {
		t.Fatalf("queue not emptied: queue=%v calls=%v", se.Queue(), d.calls)
	}
}

func TestDequeueAndDeleteRemoveQueuedRuns(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b", "c")
	gate := make(chan struct{})
	d.gates["a"] = gate
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	B := createNamed(t, se, "B", stage(item("b")))
	C := createNamed(t, se, "C", stage(item("c")))
	se.RunOrQueue(A.ID, "start")
	se.RunOrQueue(B.ID, "start")
	se.RunOrQueue(C.ID, "start")
	q := se.Queue()
	if !se.Dequeue(q[0].ID) || se.Dequeue(q[0].ID) {
		t.Fatal("dequeue should succeed once")
	}
	if err := se.Delete(C.ID); err != nil {
		t.Fatal(err)
	}
	if len(se.Queue()) != 0 {
		t.Fatalf("queue %v, want empty", se.Queue())
	}
	close(gate)
	waitIdle(t, se)
	if d.callIndex("start:b") >= 0 || d.callIndex("start:c") >= 0 {
		t.Fatalf("removed runs still ran: %v", d.calls)
	}
}

func TestAbortChecksSequence(t *testing.T) {
	d := newFakeSeqDocker(false, "a")
	gate := make(chan struct{})
	d.gates["a"] = gate
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	B := createNamed(t, se, "B", stage(item("a")))
	se.RunOrQueue(A.ID, "start")
	if err := se.AbortExecution(B.ID); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("abort of a sequence that is not running: %v", err)
	}
	close(gate)
	if ex := waitDone(t, se); ex.Status != "complete" {
		t.Fatalf("status %s", ex.Status)
	}
}

func TestQueuedRunsGetTheirOwnRunID(t *testing.T) {
	d := newFakeSeqDocker(true, "a")
	gate := make(chan struct{})
	d.gates["a"] = gate
	d.ctrs["a"].running = false
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	se.RunOrQueue(A.ID, "start")
	first := se.GetExecution().RunID
	se.RunOrQueue(A.ID, "stop")
	close(gate)
	waitIdle(t, se)
	if second := se.GetExecution().RunID; second == first {
		t.Fatal("queued run reused the previous run's RunID")
	}
}

// --- fixed chain (ThenStart) ---

func makeChain(t *testing.T, se *SequenceExecutor) (A, B, C Sequence) {
	t.Helper()
	C = createNamed(t, se, "C", stage(item("c")))
	var err error
	B, err = se.Create(Sequence{Name: "B", Stages: []Stage{stage(item("b"))}, ThenStart: C.ID})
	if err != nil {
		t.Fatal(err)
	}
	A, err = se.Create(Sequence{Name: "A", Stages: []Stage{stage(item("a"))}, ThenStart: B.ID})
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestChainStartRunsForward(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b", "c")
	se := newTestExecutor(t, d)
	A, _, _ := makeChain(t, se)
	if q, err := se.RunChainOrQueue(A.ID, "start"); err != nil || q {
		t.Fatalf("queued=%v err=%v", q, err)
	}
	waitIdle(t, se)
	a, b, c := d.callIndex("start:a"), d.callIndex("start:b"), d.callIndex("start:c")
	if a < 0 || !(a < b && b < c) {
		t.Fatalf("chain start order: %v", d.calls)
	}
}

func TestChainStopRunsInReverse(t *testing.T) {
	d := newFakeSeqDocker(true, "a", "b", "c")
	se := newTestExecutor(t, d)
	_, B, _ := makeChain(t, se)
	// Stopping B stops what follows it (C) first, and leaves A alone.
	se.RunChainOrQueue(B.ID, "stop")
	waitIdle(t, se)
	b, c := d.callIndex("stop:b"), d.callIndex("stop:c")
	if c < 0 || b < 0 || c > b || d.callIndex("stop:a") >= 0 {
		t.Fatalf("chain stop order: %v", d.calls)
	}
}

func TestChainRestartStopsThenStarts(t *testing.T) {
	d := newFakeSeqDocker(true, "a", "b")
	se := newTestExecutor(t, d)
	B := createNamed(t, se, "B", stage(item("b")))
	A, err := se.Create(Sequence{Name: "A", Stages: []Stage{stage(item("a"))}, ThenStart: B.ID})
	if err != nil {
		t.Fatal(err)
	}
	se.RunChainOrQueue(A.ID, "restart")
	waitIdle(t, se)
	want := []string{"stop:b", "stop:a", "start:a", "start:b"}
	if !reflect.DeepEqual(d.calls, want) {
		t.Fatalf("calls %v, want %v", d.calls, want)
	}
}

func TestChainFalseRunsOnlyThatSequence(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b", "c")
	se := newTestExecutor(t, d)
	A, _, _ := makeChain(t, se)
	se.RunOrQueue(A.ID, "start")
	waitIdle(t, se)
	if d.callIndex("start:b") >= 0 {
		t.Fatalf("chain followed without asking: %v", d.calls)
	}
}

func TestChainLoopsAndBadTargetsRefused(t *testing.T) {
	se := newTestExecutor(t, newFakeSeqDocker(false, "a", "b", "c"))
	A, _, C := makeChain(t, se)
	upd := C
	upd.ThenStart = A.ID
	if _, err := se.Update(C.ID, upd); !errors.Is(err, ErrChainLoop) {
		t.Fatalf("loop: %v", err)
	}
	upd.ThenStart = C.ID
	if _, err := se.Update(C.ID, upd); !errors.Is(err, ErrChainLoop) {
		t.Fatalf("self: %v", err)
	}
	upd.ThenStart = "nope"
	if _, err := se.Update(C.ID, upd); !errors.Is(err, ErrChainTarget) {
		t.Fatalf("missing target: %v", err)
	}
}

func TestDeleteClearsChainLinks(t *testing.T) {
	se := newTestExecutor(t, newFakeSeqDocker(false, "a", "b", "c"))
	A, B, _ := makeChain(t, se)
	if err := se.Delete(B.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := se.Get(A.ID)
	if got.ThenStart != "" {
		t.Fatalf("A still points to deleted B: %q", got.ThenStart)
	}
}

func TestChainMovesQueuedDuplicatesIntoOrder(t *testing.T) {
	// X runs, "start B" is queued; a chained restart of A -> B must end with
	// B started, after A.
	d := newFakeSeqDocker(true, "x", "a", "b")
	d.ctrs["x"].running = false
	gate := make(chan struct{})
	d.gates["x"] = gate
	se := newTestExecutor(t, d)
	X := createNamed(t, se, "X", stage(item("x")))
	B := createNamed(t, se, "B", stage(item("b")))
	A, err := se.Create(Sequence{Name: "A", Stages: []Stage{stage(item("a"))}, ThenStart: B.ID})
	if err != nil {
		t.Fatal(err)
	}
	se.RunOrQueue(X.ID, "start")
	se.RunOrQueue(B.ID, "start")
	if q, err := se.RunChainOrQueue(A.ID, "restart"); err != nil || !q {
		t.Fatalf("queued=%v err=%v", q, err)
	}
	var got []string
	for _, q := range se.Queue() {
		got = append(got, q.Mode+":"+q.SequenceID)
	}
	want := []string{"stop:" + B.ID, "stop:" + A.ID, "start:" + A.ID, "start:" + B.ID}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("queue %v, want %v", got, want)
	}
	close(gate)
	waitIdle(t, se)
	if !d.ctrs["b"].running || !d.ctrs["a"].running {
		t.Fatalf("a or b left stopped: %v", d.calls)
	}
}

func TestLoadDropsDanglingChainLinks(t *testing.T) {
	p := withTempSequencesPath(t)
	data := `{"sequences":[{"id":"p","name":"P","schemaVersion":2,"thenStart":"media","stages":[{"items":[{"container":"a","ready":"started"}]}]}]}`
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	se := newSequenceExecutor(newFakeSeqDocker(false, "a"))
	defer se.Close()
	got, _ := se.Get("p")
	if got.ThenStart != "" {
		t.Fatalf("dangling link kept: %q", got.ThenStart)
	}
}

// --- chain failure policy ---

func chainAB(t *testing.T, se *SequenceExecutor, policy string, retries, delay int) (Sequence, Sequence) {
	t.Helper()
	B := createNamed(t, se, "B", stage(item("b")))
	A, err := se.Create(Sequence{Name: "A", Stages: []Stage{stage(critical("a"))}, ThenStart: B.ID,
		OnChainFailure: policy, ChainRetries: retries, ChainRetryDelaySeconds: delay})
	if err != nil {
		t.Fatal(err)
	}
	return A, B
}

func countCalls(d *fakeSeqDocker, call string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.calls {
		if c == call {
			n++
		}
	}
	return n
}

func TestChainFailureStopsChainByDefault(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.startErr["a"] = errors.New("boom")
	se := newTestExecutor(t, d)
	A, _ := chainAB(t, se, "", 0, 0)
	se.RunChainOrQueue(A.ID, "start")
	ex := waitDone(t, se)
	waitIdle(t, se)
	if ex.Status != "failed" || !ex.ChainStopped {
		t.Fatalf("status %s chainStopped %v", ex.Status, ex.ChainStopped)
	}
	if d.callIndex("start:b") >= 0 {
		t.Fatalf("B started after A failed: %v", d.calls)
	}
}

func TestChainFailureContinue(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.startErr["a"] = errors.New("boom")
	se := newTestExecutor(t, d)
	A, _ := chainAB(t, se, "continue", 0, 0)
	se.RunChainOrQueue(A.ID, "start")
	waitDone(t, se)
	waitIdle(t, se)
	if d.callIndex("start:b") < 0 {
		t.Fatalf("B not started with continue: %v", d.calls)
	}
}

func TestChainFailureRetryThenGoesOn(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.failTimes["a"] = 2
	se := newTestExecutor(t, d)
	A, _ := chainAB(t, se, "retry", 3, 0)
	se.RunChainOrQueue(A.ID, "start")
	waitIdle(t, se)
	if n := countCalls(d, "start:a"); n != 3 {
		t.Fatalf("tries %d, want 3", n)
	}
	if d.callIndex("start:b") < 0 {
		t.Fatalf("B not started after a successful retry: %v", d.calls)
	}
}

func TestChainFailureRetryGivesUp(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.startErr["a"] = errors.New("boom")
	se := newTestExecutor(t, d)
	A, _ := chainAB(t, se, "retry", 2, 0)
	se.RunChainOrQueue(A.ID, "start")
	waitIdle(t, se)
	if n := countCalls(d, "start:a"); n != 3 {
		t.Fatalf("tries %d, want 3 (1 + 2 retries)", n)
	}
	ex := se.GetExecution()
	if ex.Status != "failed" || !ex.ChainStopped || d.callIndex("start:b") >= 0 {
		t.Fatalf("status %s chainStopped %v calls %v", ex.Status, ex.ChainStopped, d.calls)
	}
}

func TestChainRetryWaitCanBeCancelled(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.startErr["a"] = errors.New("boom")
	se := newTestExecutor(t, d)
	A, _ := chainAB(t, se, "retry", 3, 300)
	se.RunChainOrQueue(A.ID, "start")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ex := se.GetExecution(); ex != nil && strings.HasPrefix(ex.Phase, "retry-wait") {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if err := se.AbortExecution(A.ID); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "aborted" {
		t.Fatalf("status %s", ex.Status)
	}
	waitIdle(t, se)
	if d.callIndex("start:b") >= 0 {
		t.Fatal("B started after cancel")
	}
}

func TestChainFailurePolicyValidation(t *testing.T) {
	se := newTestExecutor(t, newFakeSeqDocker(false, "a"))
	if _, err := se.Create(Sequence{Name: "X", Stages: []Stage{stage(item("a"))}, OnChainFailure: "maybe"}); err == nil {
		t.Fatal("bad policy accepted")
	}
	if _, err := se.Create(Sequence{Name: "Y", Stages: []Stage{stage(item("a"))}, OnChainFailure: "retry", ChainRetries: 11}); err == nil {
		t.Fatal("11 retries accepted")
	}
	got, err := se.Create(Sequence{Name: "Z", Stages: []Stage{stage(item("a"))}, OnChainFailure: "retry"})
	if err != nil || got.ChainRetries != defaultChainRetries {
		t.Fatalf("default retries: %v %d", err, got.ChainRetries)
	}
}

func TestRunningHealthyItemStillWaitsForHealthy(t *testing.T) {
	// A container left running after a failed health check must not pass a
	// "healthy" gate just because it already runs.
	d := newFakeSeqDocker(true, "db", "app")
	d.ctrs["app"].running = false
	d.ctrs["db"].health = "starting"
	se := newTestExecutor(t, d)
	seq := mustCreate(t, se, stage(StageItem{Container: "db", Ready: readyHealthy, Critical: true}), stage(item("app")))
	go func() {
		time.Sleep(1500 * time.Millisecond)
		d.mu.Lock()
		d.ctrs["db"].health = "healthy"
		d.mu.Unlock()
	}()
	began := time.Now()
	if err := se.StartSequence(seq.ID); err != nil {
		t.Fatal(err)
	}
	if ex := waitDone(t, se); ex.Status != "complete" {
		t.Fatalf("status %s", ex.Status)
	}
	if time.Since(began) < time.Second {
		t.Fatal("running db passed the healthy gate without waiting")
	}
}

// --- shared-aware stop ---

func TestStopKeepsContainerUsedByRunningSequence(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "a1", "b1")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("db")), stage(item("a1")))
	createNamed(t, se, "B", stage(item("db")), stage(item("b1")))
	if _, err := se.Request(A.ID, "stop", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, se)
	if d.callIndex("stop:db") >= 0 || d.callIndex("stop:a1") < 0 {
		t.Fatalf("calls %v, want a1 stopped and db kept", d.calls)
	}
	if got := stepStatus(*se.GetExecution(), "db"); got != "kept" {
		t.Fatalf("db status %q, want kept", got)
	}
	if ex := se.GetExecution(); ex.Status != "complete" {
		t.Fatalf("run status %q", ex.Status)
	}
}

func TestStopSharedOptionStopsEverything(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "a1", "b1")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("db")), stage(item("a1")))
	createNamed(t, se, "B", stage(item("db")), stage(item("b1")))
	se.Request(A.ID, "stop", RunOptions{StopShared: true})
	waitIdle(t, se)
	if d.callIndex("stop:db") < 0 {
		t.Fatalf("calls %v, want db stopped", d.calls)
	}
}

func TestStopStopsSharedWhenOtherSequenceIsDown(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "a1", "b1")
	d.ctrs["b1"].running = false
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("db")), stage(item("a1")))
	// B's only other container is stopped, and a1 does not count: this
	// run stops it.
	createNamed(t, se, "B", stage(item("db")), stage(item("b1"), item("a1")))
	se.Request(A.ID, "stop", RunOptions{})
	waitIdle(t, se)
	if d.callIndex("stop:db") < 0 {
		t.Fatalf("calls %v, want db stopped", d.calls)
	}
}

func TestChainStopStopsSharedWithTheLastUser(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "a1", "b1")
	se := newTestExecutor(t, d)
	B := createNamed(t, se, "B", stage(item("db")), stage(item("b1")))
	A, err := se.Create(Sequence{Name: "A", Stages: []Stage{stage(item("db")), stage(item("a1"))}, ThenStart: B.ID})
	if err != nil {
		t.Fatal(err)
	}
	// B stops first and keeps db (A still runs), then A stops it.
	se.Request(A.ID, "stop", RunOptions{Chain: true})
	waitIdle(t, se)
	want := []string{"stop:b1", "stop:a1", "stop:db"}
	if !reflect.DeepEqual(d.calls, want) {
		t.Fatalf("calls %v, want %v", d.calls, want)
	}
}

func TestRestartLeavesSharedRunning(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "a1", "b1")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("db")), stage(item("a1")))
	createNamed(t, se, "B", stage(item("db")), stage(item("b1")))
	se.Request(A.ID, "restart", RunOptions{})
	waitIdle(t, se)
	want := []string{"stop:a1", "start:a1"}
	if !reflect.DeepEqual(d.calls, want) {
		t.Fatalf("calls %v, want %v", d.calls, want)
	}
}

func TestQueuedStopKeepsStopSharedOption(t *testing.T) {
	d := newFakeSeqDocker(true, "db", "a1", "b1", "x")
	d.ctrs["x"].running = false
	gate := make(chan struct{})
	d.gates["x"] = gate
	se := newTestExecutor(t, d)
	X := createNamed(t, se, "X", stage(item("x")))
	A := createNamed(t, se, "A", stage(item("db")), stage(item("a1")))
	createNamed(t, se, "B", stage(item("db")), stage(item("b1")))
	se.Request(X.ID, "start", RunOptions{})
	queued, err := se.Request(A.ID, "stop", RunOptions{StopShared: true})
	if err != nil || !queued {
		t.Fatalf("queued=%v err=%v", queued, err)
	}
	close(gate)
	waitIdle(t, se)
	if d.callIndex("stop:db") < 0 {
		t.Fatalf("calls %v, want db stopped", d.calls)
	}
}

// --- run history ---

func TestRunHistoryRecordsStart(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")), stage(item("b")))
	se.Request(A.ID, "start", RunOptions{})
	waitIdle(t, se)
	runs, err := se.Runs(A.ID)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %v err %v", runs, err)
	}
	r := runs[0]
	if r.Mode != "start" || r.Trigger != "manual" || r.Result != "complete" || len(r.Items) != 2 || r.Items[0].Status != "done" || r.StopItems != nil {
		t.Fatalf("record %+v", r)
	}
}

func TestRunHistoryRestartKeepsBothHalves(t *testing.T) {
	d := newFakeSeqDocker(true, "a", "b")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")), stage(item("b")))
	se.Request(A.ID, "restart", RunOptions{})
	waitIdle(t, se)
	runs, _ := se.Runs(A.ID)
	if len(runs) != 1 {
		t.Fatalf("want one record for a restart, got %d", len(runs))
	}
	r := runs[0]
	if r.Mode != "restart" || len(r.StopItems) != 2 || r.StopItems[0].Container != "b" || r.StopItems[0].Log != "Stopped" || len(r.Items) != 2 || r.Items[0].Container != "a" {
		t.Fatalf("record %+v", r)
	}
	if r.Duration <= 0 || r.StartedAt.IsZero() {
		t.Fatalf("timing %+v", r)
	}
}

func TestRunHistoryFailureAndLimit(t *testing.T) {
	d := newFakeSeqDocker(false, "a")
	d.startErr["a"] = errors.New("boom")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(critical("a")))
	for i := 0; i < maxRunsPerSequence+3; i++ {
		se.Request(A.ID, "start", RunOptions{})
		waitIdle(t, se)
	}
	runs, _ := se.Runs(A.ID)
	if len(runs) != maxRunsPerSequence {
		t.Fatalf("kept %d runs, want %d", len(runs), maxRunsPerSequence)
	}
	if runs[0].Result != "failed" || runs[0].Error == "" || runs[0].Items[0].Status != "failed" {
		t.Fatalf("record %+v", runs[0])
	}
}

func TestRunHistorySurvivesRestartOfConstat(t *testing.T) {
	d := newFakeSeqDocker(false, "a")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	se.Request(A.ID, "start", RunOptions{})
	waitIdle(t, se)
	se.Close()
	se2 := newSequenceExecutor(d)
	defer se2.Close()
	runs, err := se2.Runs(A.ID)
	if err != nil || len(runs) != 1 || runs[0].Result != "complete" {
		t.Fatalf("after reload: %v %v", runs, err)
	}
}

func TestRunHistoryGoesWithDeletedSequence(t *testing.T) {
	d := newFakeSeqDocker(false, "a")
	se := newTestExecutor(t, d)
	A := createNamed(t, se, "A", stage(item("a")))
	se.Request(A.ID, "start", RunOptions{})
	waitIdle(t, se)
	if err := se.Delete(A.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.Runs(A.ID); !errors.Is(err, ErrSeqNotFound) {
		t.Fatalf("err %v", err)
	}
	se.mu.RLock()
	n := len(se.runs[A.ID])
	se.mu.RUnlock()
	if n != 0 {
		t.Fatalf("history left behind: %d", n)
	}
}

func TestRunHistoryNamesAutoTrigger(t *testing.T) {
	d := newFakeSeqDocker(true, "gate", "dep")
	se := newTestExecutor(t, d)
	seq, err := se.Create(Sequence{Name: "S", Stages: []Stage{stage(critical("gate")), stage(item("dep"))}, OnRequiredFailure: "stop"})
	if err != nil {
		t.Fatal(err)
	}
	se.dispatchTrigger("gate", "failure")
	waitIdle(t, se)
	runs, _ := se.Runs(seq.ID)
	if len(runs) != 1 || runs[0].Trigger != "auto: gate went down" || !runs[0].Cascade || runs[0].Mode != "stop" {
		t.Fatalf("runs %+v", runs)
	}
}

// --- notifications ---

type notifyLog struct {
	mu  sync.Mutex
	got []SeqRunRecord
}

func (n *notifyLog) fn(_ Sequence, r SeqRunRecord) {
	n.mu.Lock()
	n.got = append(n.got, r)
	n.mu.Unlock()
}

func (n *notifyLog) count() int {
	// The notifier runs in its own goroutine; give it a moment.
	time.Sleep(30 * time.Millisecond)
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.got)
}

func TestNotifyOnFailureOnly(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	d.startErr["b"] = errors.New("boom")
	se := newTestExecutor(t, d)
	var n notifyLog
	se.SetNotifier(n.fn)
	ok, err := se.Create(Sequence{Name: "OK", Stages: []Stage{stage(item("a"))}, Notify: "failure"})
	if err != nil {
		t.Fatal(err)
	}
	bad, _ := se.Create(Sequence{Name: "Bad", Stages: []Stage{stage(critical("b"))}, Notify: "failure"})
	se.Request(ok.ID, "start", RunOptions{})
	waitIdle(t, se)
	if c := n.count(); c != 0 {
		t.Fatalf("a run that went fine notified (%d)", c)
	}
	se.Request(bad.ID, "start", RunOptions{})
	waitIdle(t, se)
	if c := n.count(); c != 1 || n.got[0].Result != "failed" {
		t.Fatalf("want one failure notice, got %+v", n.got)
	}
}

func TestNotifyAlwaysAndNever(t *testing.T) {
	d := newFakeSeqDocker(false, "a", "b")
	se := newTestExecutor(t, d)
	var n notifyLog
	se.SetNotifier(n.fn)
	always, _ := se.Create(Sequence{Name: "Always", Stages: []Stage{stage(item("a"))}, Notify: "always"})
	never, _ := se.Create(Sequence{Name: "Never", Stages: []Stage{stage(item("b"))}})
	se.Request(always.ID, "start", RunOptions{})
	waitIdle(t, se)
	se.Request(never.ID, "start", RunOptions{})
	waitIdle(t, se)
	if c := n.count(); c != 1 || n.got[0].SequenceID != always.ID {
		t.Fatalf("got %+v", n.got)
	}
}

func TestNotifySkipsCancelledRun(t *testing.T) {
	d := newFakeSeqDocker(false, "a")
	gate := make(chan struct{})
	d.gates["a"] = gate
	se := newTestExecutor(t, d)
	var n notifyLog
	se.SetNotifier(n.fn)
	A, _ := se.Create(Sequence{Name: "A", Stages: []Stage{stage(item("a"))}, Notify: "always"})
	se.Request(A.ID, "start", RunOptions{})
	time.Sleep(20 * time.Millisecond)
	se.AbortExecution(A.ID)
	waitIdle(t, se)
	close(gate)
	if c := n.count(); c != 0 {
		t.Fatalf("cancelled run notified: %+v", n.got)
	}
}

func TestNotifyValidation(t *testing.T) {
	se := newTestExecutor(t, newFakeSeqDocker(false, "a"))
	if _, err := se.Create(Sequence{Name: "X", Stages: []Stage{stage(item("a"))}, Notify: "sometimes"}); err == nil {
		t.Fatal("bad notify value accepted")
	}
	s, err := se.Create(Sequence{Name: "Y", Stages: []Stage{stage(item("a"))}, Notify: "never"})
	if err != nil || s.Notify != "" {
		t.Fatalf("never: %v %q", err, s.Notify)
	}
}

func TestSeqRunMessage(t *testing.T) {
	seq := Sequence{Name: "Media"}
	rec := SeqRunRecord{Mode: "start", Trigger: "auto: plex came back up", Cascade: true, Duration: 75, Result: "failed", Attempts: 3, ChainStopped: true,
		Error: "critical step tautulli failed: boom",
		Items: []RunItem{{Container: "tautulli", Status: "failed", Log: "Failed to start: boom"}, {Container: "overseerr", Status: "done"}}}
	m := buildSeqRunMessage(seq, rec)
	want := seqRunMessage{Title: "Sequence failed: Media", Lines: []string{
		"Start of the stages after the critical container, started automatically, plex came back up, took 1 min 15 s.",
		"Tried 3 times.",
		"Failed: tautulli (Failed to start: boom).",
		"The rest of the chain was not started.",
	}}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("got %#v", m)
	}
	ok := buildSeqRunMessage(seq, SeqRunRecord{Mode: "stop", Trigger: "manual", Duration: 3.24, Result: "complete",
		Items: []RunItem{{Container: "db", Status: "kept"}}})
	if ok.Title != "Sequence done: Media" || ok.Lines[0] != "Stop, started by hand, took 3.2 s." || ok.Lines[1] != "Left running, another sequence uses it: db." {
		t.Fatalf("got %#v", ok)
	}
}

// --- queued automatic reactions ---

// busyWith starts a run of a one-container sequence whose start blocks
// until the returned func is called.
func busyWith(t *testing.T, se *SequenceExecutor, d *fakeSeqDocker) func() {
	t.Helper()
	d.mu.Lock()
	d.ctrs["blocker"] = &fakeSeqCtr{}
	gate := make(chan struct{})
	d.gates["blocker"] = gate
	d.mu.Unlock()
	X := createNamed(t, se, "Blocker", stage(item("blocker")))
	if _, err := se.Request(X.ID, "start", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	return func() { close(gate) }
}

func failureSeq(t *testing.T, se *SequenceExecutor) Sequence {
	t.Helper()
	zero := 0
	seq, err := se.Create(Sequence{Name: "S", Stages: []Stage{stage(critical("gate")), stage(item("dep"))},
		OnRequiredFailure: "stop", OnRequiredFailureDelaySeconds: &zero, OnRequiredRecovery: "restart"})
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func TestAutoReactionQueuedWhileBusy(t *testing.T) {
	d := newFakeSeqDocker(true, "gate", "dep")
	se := newTestExecutor(t, d)
	S := failureSeq(t, se)
	release := busyWith(t, se, d)
	d.mu.Lock()
	d.ctrs["gate"].running = false
	d.mu.Unlock()
	se.dispatchTrigger("gate", "failure")
	q := se.Queue()
	if len(q) != 1 || q[0].TriggerContainer != "gate" || q[0].Mode != "stop" {
		t.Fatalf("queue %+v", q)
	}
	se.dispatchTrigger("gate", "failure") // same reaction is queued once
	if len(se.Queue()) != 1 {
		t.Fatalf("duplicate queued: %+v", se.Queue())
	}
	release()
	waitIdle(t, se)
	if d.callIndex("stop:dep") < 0 {
		t.Fatalf("dependent not stopped: %v", d.calls)
	}
	runs, _ := se.Runs(S.ID)
	if len(runs) != 1 || runs[0].Trigger != "auto: gate went down" || !runs[0].Cascade {
		t.Fatalf("runs %+v", runs)
	}
}

func TestQueuedAutoReactionSkippedWhenStale(t *testing.T) {
	d := newFakeSeqDocker(true, "gate", "dep")
	se := newTestExecutor(t, d)
	S := failureSeq(t, se)
	release := busyWith(t, se, d)
	se.dispatchTrigger("gate", "failure") // gate is running again by the time it runs
	release()
	waitIdle(t, se)
	if d.callIndex("stop:dep") >= 0 {
		t.Fatalf("stale reaction ran: %v", d.calls)
	}
	runs, _ := se.Runs(S.ID)
	if len(runs) != 1 || runs[0].Items[0].Status != "skipped" || !strings.Contains(runs[0].Items[0].Log, "running again") {
		t.Fatalf("runs %+v", runs)
	}
}

func TestManualChainKeepsQueuedAutoReaction(t *testing.T) {
	d := newFakeSeqDocker(true, "gate", "dep")
	se := newTestExecutor(t, d)
	S := failureSeq(t, se)
	release := busyWith(t, se, d)
	defer release()
	se.dispatchTrigger("gate", "failure")
	other := createNamed(t, se, "Other", stage(item("dep")))
	if _, err := se.Request(other.ID, "stop", RunOptions{Chain: true}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, q := range se.Queue() {
		if q.SequenceID == S.ID && q.TriggerContainer == "gate" {
			found = true
		}
	}
	if !found {
		t.Fatalf("auto reaction lost: %+v", se.Queue())
	}
}

// --- escalation fires the failure reaction once ---

func runEventLoop(t *testing.T, se *SequenceExecutor) chan Event {
	t.Helper()
	ch := make(chan Event, 16)
	go se.restartEventLoop(ch)
	return ch
}

func TestEscalationFiresFailureOnce(t *testing.T) {
	d := newFakeSeqDocker(true, "gate", "dep")
	se := newTestExecutor(t, d)
	S := failureSeq(t, se)
	ch := runEventLoop(t, se)
	// The manager stops the container, then reports that it gave up.
	d.mu.Lock()
	d.ctrs["gate"].running = false
	d.mu.Unlock()
	ch <- Event{Type: "state", Action: "stopped", Container: "gate"}
	ch <- Event{Type: "restart", Action: "auto-restart-exhausted", Container: "gate"}
	time.Sleep(100 * time.Millisecond)
	waitIdle(t, se)
	ch <- Event{Type: "state", Action: "died", Container: "gate"}
	time.Sleep(100 * time.Millisecond)
	waitIdle(t, se)
	runs, _ := se.Runs(S.ID)
	if len(runs) != 1 {
		t.Fatalf("want one failure reaction, got %d: %+v", len(runs), runs)
	}
}

func TestFailureArmsAgainAfterComingBack(t *testing.T) {
	d := newFakeSeqDocker(true, "gate", "dep")
	se := newTestExecutor(t, d)
	S := failureSeq(t, se)
	ch := runEventLoop(t, se)
	ch <- Event{Type: "restart", Action: "auto-restart-exhausted", Container: "gate"}
	time.Sleep(50 * time.Millisecond)
	waitIdle(t, se)
	ch <- Event{Type: "state", Action: "started", Container: "gate"} // recovery: restarts dep
	time.Sleep(50 * time.Millisecond)
	waitIdle(t, se)
	d.mu.Lock()
	d.ctrs["gate"].running = false
	d.mu.Unlock()
	ch <- Event{Type: "state", Action: "died", Container: "gate"} // a new outage
	time.Sleep(100 * time.Millisecond)
	waitIdle(t, se)
	runs, _ := se.Runs(S.ID)
	modes := []string{}
	for _, r := range runs {
		modes = append(modes, r.Mode)
	}
	if !reflect.DeepEqual(modes, []string{"stop", "restart", "stop"}) {
		t.Fatalf("runs newest first: %v", modes)
	}
}
