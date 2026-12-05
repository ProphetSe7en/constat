package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

// maxRunsPerSequence is how many finished runs are kept per sequence.
const maxRunsPerSequence = 20

// SeqRunRecord is one finished run, as shown under Recent runs.
type SeqRunRecord struct {
	RunID      string `json:"runId"`
	SequenceID string `json:"sequenceId"`
	Mode       string `json:"mode"` // start, stop, restart
	// Trigger says what started the run: "manual", or for an automatic
	// run "auto: <container> went down" / "auto: <container> came back up".
	Trigger   string    `json:"trigger"`
	ChainID   string    `json:"chainId,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	Duration  float64   `json:"duration"` // seconds
	Result    string    `json:"result"`   // complete, failed, aborted
	Error     string    `json:"error,omitempty"`
	// ChainStopped: this failure stopped the rest of its chain.
	ChainStopped bool `json:"chainStopped,omitempty"`
	Attempts     int  `json:"attempts,omitempty"` // tries used, when the run could retry
	// Cascade is set for an automatic run that handled only the stages
	// after a critical container.
	Cascade bool `json:"cascade,omitempty"`
	// StopItems holds the stop half of a restart; Items the start half,
	// or the only half of a start or stop.
	StopItems []RunItem `json:"stopItems,omitempty"`
	Items     []RunItem `json:"items"`
}

// RunItem is the outcome for one container in a run.
type RunItem struct {
	Container string  `json:"container"`
	Status    string  `json:"status"`
	Elapsed   float64 `json:"elapsed,omitempty"`
	Log       string  `json:"log,omitempty"`
}

type runsFile struct {
	Runs map[string][]SeqRunRecord `json:"runs"` // sequence id -> newest first
}

// runsPath sits next to the sequences file, so tests that move one move both.
func runsPath() string {
	return filepath.Join(filepath.Dir(sequencesPath), "sequence-runs.json")
}

func runItems(steps []SeqStepState) []RunItem {
	out := make([]RunItem, 0, len(steps))
	for _, s := range steps {
		out = append(out, RunItem{Container: s.Container, Status: s.Status, Elapsed: s.Elapsed, Log: s.Log})
	}
	return out
}

// recordRunLocked adds the finished execution to the history and returns
// the record. Caller holds se.mu and has set the final status.
func (se *SequenceExecutor) recordRunLocked(ex *SeqExecution) (SeqRunRecord, bool) {
	if se.findLocked(ex.SequenceID) == nil {
		return SeqRunRecord{}, false
	}
	started := ex.runStartedAt
	if started.IsZero() {
		started = ex.StartedAt
	}
	trigger := ex.Trigger
	if trigger == "" {
		trigger = "manual"
	}
	rec := SeqRunRecord{
		RunID:        ex.RunID,
		SequenceID:   ex.SequenceID,
		Mode:         ex.Mode,
		Trigger:      trigger,
		ChainID:      ex.ChainID,
		StartedAt:    started,
		Duration:     time.Since(started).Seconds(),
		Result:       ex.Status,
		Error:        ex.Error,
		ChainStopped: ex.ChainStopped,
		Cascade:      ex.cascade,
		Items:        runItems(ex.Steps),
	}
	if ex.MaxAttempts > 0 {
		rec.Attempts = ex.Attempt
	}
	if ex.stopSteps != nil {
		rec.StopItems = runItems(ex.stopSteps)
	}
	if se.runs == nil {
		se.runs = make(map[string][]SeqRunRecord)
	}
	list := append([]SeqRunRecord{rec}, se.runs[ex.SequenceID]...)
	if len(list) > maxRunsPerSequence {
		list = list[:maxRunsPerSequence]
	}
	se.runs[ex.SequenceID] = list
	return rec, true
}

// Runs returns the finished runs of a sequence, newest first.
func (se *SequenceExecutor) Runs(id string) ([]SeqRunRecord, error) {
	se.mu.RLock()
	defer se.mu.RUnlock()
	if se.findLocked(id) == nil {
		return nil, ErrSeqNotFound
	}
	out := make([]SeqRunRecord, len(se.runs[id]))
	copy(out, se.runs[id])
	return out, nil
}

func (se *SequenceExecutor) loadRuns() {
	data, err := os.ReadFile(runsPath())
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("SequenceExecutor: failed to read run history: %v", err)
		}
		return
	}
	var f runsFile
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("SequenceExecutor: failed to parse run history: %v", err)
		return
	}
	se.mu.Lock()
	defer se.mu.Unlock()
	se.runs = make(map[string][]SeqRunRecord)
	for id, list := range f.Runs {
		if se.findLocked(id) == nil {
			continue // sequence deleted while constat was down
		}
		if len(list) > maxRunsPerSequence {
			list = list[:maxRunsPerSequence]
		}
		se.runs[id] = list
	}
}

func (se *SequenceExecutor) saveRuns() {
	se.mu.RLock()
	f := runsFile{Runs: make(map[string][]SeqRunRecord, len(se.runs))}
	for id, list := range se.runs {
		f.Runs[id] = append([]SeqRunRecord(nil), list...)
	}
	se.mu.RUnlock()
	data, err := json.Marshal(f)
	if err != nil {
		log.Printf("SequenceExecutor: failed to marshal run history: %v", err)
		return
	}
	p := runsPath()
	if err := atomicWriteFile(p, data, 0664); err != nil {
		log.Printf("SequenceExecutor: failed to write run history: %v", err)
		return
	}
	if err := os.Chown(p, 99, 100); err != nil && !os.IsPermission(err) {
		log.Printf("SequenceExecutor: failed to chown run history: %v", err)
	}
}
