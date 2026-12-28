package server

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

// The metrics are numbers with labels from the lists in this file, and never a name, a title or a text. When
// something isn't known, they say the worse of what it could be, or nothing.

// monitored holds the kinds of run that every server does, with the outcomes that each can have.
var monitored = []monitoredKind{
	{result.KindPlan, []store.Outcome{store.Planned, store.DidFail, store.WasInterrupted, store.NotFinished, store.Unknown},
		[]result.Status{result.NoChanges, result.Changes, result.Failed, result.Blocked, result.Unknown}},
}

// monitoredApplies is for a server that applies the branch, and monitoredChecks for one that checks for drift. For any other, zeros
// would look as if all were well.
var (
	monitoredApplies = monitoredKind{result.KindApply,
		[]store.Outcome{store.Applied, store.DidFail, store.WasInterrupted, store.WasBlocked, store.NotFinished, store.Unknown},
		[]result.Status{result.Applied, result.Failed, result.Blocked, result.Unknown}}
	monitoredChecks = monitoredKind{result.KindDrift,
		[]store.Outcome{store.Clean, store.Drifted, store.DidFail, store.WasInterrupted, store.NotFinished, store.Unknown},
		[]result.Status{result.NoChanges, result.Changes, result.Failed, result.Blocked, result.Unknown}}
)

// driftUnknown is the state if nothing has been checked since the last apply.
const driftUnknown = "unknown"

// driftStates holds what gruntled_drift_state can say. Exactly one of them is 1.
var driftStates = []string{string(result.Clean), string(result.Drifted), string(result.Incomplete), string(notConverged), driftUnknown}

type monitoredKind struct {
	kind     result.Kind
	outcomes []store.Outcome
	statuses []result.Status
}

// has reports whether an outcome has a series of its own, or needs none because the run isn't over.
func (k monitoredKind) has(outcome store.Outcome) bool {
	return outcome == store.IsRunning || slices.Contains(k.outcomes, outcome)
}

// metrics returns everything in Prometheus' text format, or an error if the saved runs can't be read.
func (s *server) metrics() ([]byte, error) {
	var out bytes.Buffer
	metric(&out, "gruntled_last_successful_poll_timestamp_seconds", "When a poll last listed the pull requests and, if the server applies or checks for drift, found the branch. It is 0 if none ever did.")
	sample(&out, "gruntled_last_successful_poll_timestamp_seconds", unix(s.monitor.lastPoll()))
	metric(&out, "gruntled_apply_blocked", "Whether applies are blocked because a state may not be saved. Also 1 if nobody knows.")
	sample(&out, "gruntled_apply_blocked", one(s.blockedApplies() != nil))
	if s.applies.applying() {
		metric(&out, "gruntled_apply_gave_up", "Whether a commit was given up since the last successful apply. Also 1 if nobody knows.")
		sample(&out, "gruntled_apply_gave_up", one(s.applies.gaveUp()))
	}
	if s.config.driftSchedule != nil {
		metric(&out, "gruntled_drift_state", "What is known about drift now. Exactly one state is 1.")
		state := s.applies.driftState()
		for _, other := range driftStates {
			sample(&out, "gruntled_drift_state", one(state == other), "state", other)
		}
	}
	metric(&out, "gruntled_queue_length", "Commits that wait for a run to start. Missing until GitHub has listed the pull requests.")
	if length, known := s.backlog.len(); known {
		sample(&out, "gruntled_queue_length", float64(length))
	}
	metric(&out, "gruntled_volume_full", "Whether a volume is full, so that no run starts. Also 1 if nobody knows.")
	for _, volume := range s.config.volumes() {
		sample(&out, "gruntled_volume_full", one(isFull(volume.dir)), "volume", volume.label())
	}

	var last, duration, units bytes.Buffer
	clock := s.monitor.clock
	kinds := monitored
	if s.applies.applying() {
		kinds = append(slices.Clone(kinds), monitoredApplies)
	}
	if s.applies != nil {
		kinds = append(slices.Clone(kinds), monitoredChecks)
	}
	for _, of := range kinds {
		runs, err := s.history.Of(of.kind)
		if err != nil {
			return nil, err
		}
		// The names of runs don't say which one is newer if the clock was set back in between.
		slices.SortStableFunc(runs, func(a, b store.Digest) int {
			switch {
			case a.At.After(b.At):
				return -1
			case b.At.After(a.At):
				return 1
			}
			return 0
		})
		for _, outcome := range of.outcomes {
			var at time.Time
			newest := slices.IndexFunc(runs, func(run store.Digest) bool {
				return run.Outcome == outcome || outcome == store.Unknown && !of.has(run.Outcome)
			})
			if newest >= 0 {
				at = clock.Time(runs[newest].At)
			}
			sample(&last, "gruntled_last_run_timestamp_seconds", unix(at), "kind", string(of.kind),
				"result", strings.ReplaceAll(strings.ToLower(string(outcome)), " ", "_"))
		}
		// A run that was cut short or never started says nothing about units.
		newest := slices.IndexFunc(runs, func(run store.Digest) bool {
			return !slices.Contains([]store.Outcome{store.IsRunning, store.WasInterrupted, store.NotFinished, store.WasBlocked}, run.Outcome)
		})
		if newest < 0 {
			continue
		}
		if took := runs[newest].Took; took != nil {
			sample(&duration, "gruntled_run_duration_seconds", took.Seconds(), "kind", string(of.kind))
		}
		if counts := runs[newest].Units; counts != nil {
			for _, status := range of.statuses {
				sample(&units, "gruntled_units", float64(counts[status]), "kind", string(of.kind), "status", string(status))
			}
		}
	}
	metric(&out, "gruntled_last_run_timestamp_seconds", "When the last run with a result ended, or started if its end isn't known. 0 if there is none.")
	out.Write(last.Bytes())
	metric(&out, "gruntled_run_duration_seconds", "How long the last run took. Missing if that isn't known.")
	out.Write(duration.Bytes())
	metric(&out, "gruntled_units", "Units of the last run by status. Missing if they aren't known.")
	out.Write(units.Bytes())
	return out.Bytes(), nil
}

// metric starts a metric. All of them are gauges.
func metric(out *bytes.Buffer, name, help string) {
	fmt.Fprintf(out, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
}

// sample writes one value. labels holds names and values in turn. The values must come from a list in this package.
func sample(out *bytes.Buffer, name string, value float64, labels ...string) {
	var pairs []string
	for i := 0; i < len(labels); i += 2 {
		pairs = append(pairs, fmt.Sprintf("%s=%q", labels[i], labels[i+1]))
	}
	if len(pairs) > 0 {
		name += "{" + strings.Join(pairs, ",") + "}"
	}
	fmt.Fprintf(out, "%s %v\n", name, value)
}

// one returns 1 for true and 0 for false.
func one(is bool) float64 {
	if is {
		return 1
	}
	return 0
}

// unix returns a time as Prometheus wants it. No time is 0, which is long enough ago to raise any alert.
func unix(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixMilli()) / 1000
}

// label is the volume's name in the metrics.
func (v volume) label() string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(v.setting, "GRUNTLED_"), "_DIR"))
}

// isFull reports whether the volume that holds a directory is full, or can't be asked. The directory doesn't have to exist.
func isFull(dir string) bool {
	for {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			break
		}
		dir = filepath.Dir(dir)
	}
	free, err := disk.Free(dir)
	return err != nil || free < disk.Low
}
