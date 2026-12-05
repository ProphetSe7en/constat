package main

import (
	"fmt"
	"strings"
)

// sequenceSchemaVersion is the on-disk format version of a Sequence.
//   - 1 (or 0, absent): a flat list of Steps, where a Required step closes a
//     parallel group.
//   - 2: an ordered list of Stages. Containers in a stage start together; the
//     next stage starts when every container in the current one is ready.
const sequenceSchemaVersion = 2

// Ready values for a StageItem.
const (
	readyStarted = "started"
	readyHealthy = "healthy"
)

// Limits for StageItem fields.
const (
	maxExtraWaitSeconds   = 300
	maxStopTimeoutSeconds = 600
	defaultStopTimeout    = 15
	maxSequenceItems      = 50
)

// Stage is a set of containers that start (and stop) together.
type Stage struct {
	Items []StageItem `json:"items"`
}

// StageItem is one container in a stage.
//
//   - Ready: when the container counts as ready, so the next stage may start.
//     "started" = the start call returned; "healthy" = its healthcheck passed
//     (a container without a healthcheck counts as healthy once running).
//   - ExtraWaitSeconds: extra wait after the container is ready.
//   - StopTimeoutSeconds: how long Docker gives it to stop before killing it.
//     0 means the default (15 s).
//   - Critical: if it fails to start, later stages are skipped, except items
//     marked RunAnyway. Auto-triggers also fire on Critical items only.
//   - RunAnyway: start this item even if an earlier stage failed. Has no
//     meaning in the first stage and is cleared there.
type StageItem struct {
	Container          string `json:"container"`
	Ready              string `json:"ready"`
	ExtraWaitSeconds   int    `json:"extraWaitSeconds,omitempty"`
	StopTimeoutSeconds int    `json:"stopTimeoutSeconds,omitempty"`
	Critical           bool   `json:"critical,omitempty"`
	RunAnyway          bool   `json:"runAnyway,omitempty"`
}

// stopTimeout returns the effective stop timeout in seconds.
func (it StageItem) stopTimeout() int {
	if it.StopTimeoutSeconds <= 0 {
		return defaultStopTimeout
	}
	return it.StopTimeoutSeconds
}

// stagesFromSteps converts the v1 step list to stages. A v1 group ends at a
// Required step, so each group becomes one stage. The v1 executor honoured
// WaitHealthy only on Required steps, so Ready is "healthy" only there.
func stagesFromSteps(steps []SeqStep) []Stage {
	var stages []Stage
	var cur []StageItem
	for _, s := range steps {
		ready := readyStarted
		if s.Required && s.WaitHealthy {
			ready = readyHealthy
		}
		cur = append(cur, StageItem{
			Container:        s.Container,
			Ready:            ready,
			ExtraWaitSeconds: s.DelaySeconds,
			Critical:         s.Required,
			RunAnyway:        s.SkipRequired,
		})
		if s.Required {
			stages = append(stages, Stage{Items: cur})
			cur = nil
		}
	}
	if len(cur) > 0 {
		stages = append(stages, Stage{Items: cur})
	}
	return stages
}

// flattenStages returns every item in stage order.
func flattenStages(stages []Stage) []StageItem {
	var out []StageItem
	for _, st := range stages {
		out = append(out, st.Items...)
	}
	return out
}

// reverseStages returns the stages in reverse order. Items keep their order
// within a stage; they run in parallel, so it carries no meaning.
func reverseStages(stages []Stage) []Stage {
	out := make([]Stage, len(stages))
	for i, st := range stages {
		out[len(stages)-1-i] = st
	}
	return out
}

func copyStages(stages []Stage) []Stage {
	if stages == nil {
		return nil
	}
	out := make([]Stage, len(stages))
	for i, st := range stages {
		out[i] = Stage{Items: append([]StageItem(nil), st.Items...)}
	}
	return out
}

// normalizeStages fills in the v2 stages from whatever a client sent. The
// web UI sends stages; a body with v1 steps (an old UI still open in a
// browser tab, or a script) is converted, and wins if both are present.
// Steps is cleared afterwards: it is never stored.
func normalizeStages(seq *Sequence) {
	if len(seq.Steps) > 0 {
		seq.Stages = stagesFromSteps(seq.Steps)
	}
	seq.Steps = nil
	seq.SchemaVersion = sequenceSchemaVersion
}

// validateStages trims and checks the stages in place. Empty stages are
// dropped, Ready defaults to "started", and RunAnyway is cleared in the
// first stage.
func validateStages(seq *Sequence) error {
	var stages []Stage
	seen := make(map[string]bool)
	total := 0
	for _, st := range seq.Stages {
		var items []StageItem
		for _, it := range st.Items {
			it.Container = strings.TrimSpace(it.Container)
			if it.Container == "" {
				return fmt.Errorf("step container name cannot be empty")
			}
			if seen[it.Container] {
				return fmt.Errorf("duplicate container: %s", it.Container)
			}
			seen[it.Container] = true
			switch it.Ready {
			case "":
				it.Ready = readyStarted
			case readyStarted, readyHealthy:
			default:
				return fmt.Errorf("ready must be 'started' or 'healthy'")
			}
			if it.ExtraWaitSeconds < 0 || it.ExtraWaitSeconds > maxExtraWaitSeconds {
				return fmt.Errorf("extra wait must be 0-%d seconds", maxExtraWaitSeconds)
			}
			if it.StopTimeoutSeconds < 0 || it.StopTimeoutSeconds > maxStopTimeoutSeconds {
				return fmt.Errorf("stop timeout must be 0-%d seconds", maxStopTimeoutSeconds)
			}
			items = append(items, it)
		}
		if len(items) == 0 {
			continue
		}
		if len(stages) == 0 {
			for i := range items {
				items[i].RunAnyway = false
			}
		}
		stages = append(stages, Stage{Items: items})
		total += len(items)
	}
	if total == 0 {
		return fmt.Errorf("at least one step is required")
	}
	if total > maxSequenceItems {
		return fmt.Errorf("maximum %d steps allowed", maxSequenceItems)
	}
	seq.Stages = stages
	return nil
}

// migrateSequence converts a v1 sequence to v2 in place. Reports whether
// anything changed.
func migrateSequence(seq *Sequence) bool {
	if seq.SchemaVersion >= sequenceSchemaVersion && len(seq.Steps) == 0 {
		return false
	}
	if len(seq.Stages) == 0 {
		seq.Stages = stagesFromSteps(seq.Steps)
	}
	seq.Steps = nil
	seq.SchemaVersion = sequenceSchemaVersion
	return true
}

// findCritical returns the stage index of the Critical item named name, and
// the item itself.
func findCritical(seq *Sequence, name string) (int, StageItem, bool) {
	for si, st := range seq.Stages {
		for _, it := range st.Items {
			if it.Container == name && it.Critical {
				return si, it, true
			}
		}
	}
	return -1, StageItem{}, false
}
