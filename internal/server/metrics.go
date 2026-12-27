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

// The metrics are numbers with labels from the lists in this file, and never a name, a title or a text. When something isn't known, they say the worse of what it could be, or nothing.

// monitored holds the kinds of run that this server does, with the outcomes that each can have. Applies and drift checks
// belong here as soon as the server does them, see section 11 of docs/design.md.
var monitored = []struct {
	kind     result.Kind
	outcomes []store.Outcome
	statuses []result.Status
}{
	{result.KindPlan, []store.Outcome{store.Planned, store.DidFail, store.WasInterrupted, store.NotFinished, store.Unknown},
		[]result.Status{result.NoChanges, result.Changes, result.Failed, result.Blocked, result.Unknown}},
}

// finishedRun is what the metrics need to know about a run that is over.
type finishedRun struct {
	outcome store.Outcome
	// at is when it ended, or when it started if nobody knows when it ended.
	at time.Time
	// took is nil if that isn't known.
	took *time.Duration
	// units has the number of units for each status. It is nil if they aren't known.
	units map[result.Status]int
}

func summarise(run *store.SavedRun, outcomes []store.Outcome) finishedRun {
	finished := finishedRun{outcome: run.Outcome(), at: run.StartedAt}
	if !slices.Contains(outcomes, finished.outcome) {
		finished.outcome = store.Unknown
	}
	if run.EndedAt != nil {
		// The clock may have been set back in between.
		took := max(0, run.EndedAt.Sub(run.StartedAt))
		finished.at, finished.took = *run.EndedAt, &took
	}
	if run.Problem == "" && len(run.Units) > 0 {
		finished.units = make(map[result.Status]int)
		for _, unit := range run.Units {
			finished.units[unit.Status]++
		}
	}
	return finished
}

// finished returns the runs of a kind that are over, newest first. m.scraping must be held.
func (m *monitor) finished(runs *store.Runs, kind result.Kind, outcomes []store.Outcome) (finished []finishedRun, err error) {
	for _, id := range runs.IDs(kind) {
		known, found := m.runs[id]
		if !found {
			run, err := runs.Get(id)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if run.Outcome() == store.IsRunning {
				continue
			}
			known = summarise(run, outcomes)
			// The others can still change, for example when a damaged file is replaced.
			if known.outcome != store.Unknown && known.outcome != store.NotFinished {
				m.runs[id] = known
			}
		}
		finished = append(finished, known)
	}
	return finished, nil
}

// metrics returns everything in Prometheus' text format, or an error if the saved runs can't be read.
func (s *server) metrics() ([]byte, error) {
	var out bytes.Buffer
	lastPoll := s.monitor.lastPoll()
	metric(&out, "gruntled_last_successful_poll_timestamp_seconds", "When GitHub last listed the pull requests, or 0 if it never did.")
	sample(&out, "gruntled_last_successful_poll_timestamp_seconds", unix(lastPoll))
	metric(&out, "gruntled_queue_length", "How much work waits for its turn.")
	sample(&out, "gruntled_queue_length", float64(s.queue.Len()))
	metric(&out, "gruntled_volume_full", "Whether a volume is full, so that no run starts. Also 1 if nobody knows.")
	for _, volume := range s.config.volumes() {
		full := 0.0
		if isFull(volume.dir) {
			full = 1
		}
		sample(&out, "gruntled_volume_full", full, "volume", volume.label())
	}
	err := s.monitor.writeRuns(&out, s.config.run.Results)
	return out.Bytes(), err
}

func (m *monitor) writeRuns(out *bytes.Buffer, results string) error {
	runs, err := store.OpenRuns(results, time.Now)
	if errors.Is(err, fs.ErrNotExist) {
		// The first poll creates the directory.
		runs, err = &store.Runs{}, nil
	}
	if err != nil {
		return err
	}
	m.scraping.Lock()
	defer m.scraping.Unlock()
	var last, duration, units bytes.Buffer
	listed := make(map[string]bool)
	for _, of := range monitored {
		for _, id := range runs.IDs(of.kind) {
			listed[id] = true
		}
		finished, err := m.finished(runs, of.kind, of.outcomes)
		if err != nil {
			return err
		}
		for _, outcome := range of.outcomes {
			var at time.Time
			for _, run := range finished {
				if run.outcome == outcome && run.at.After(at) {
					at = run.at
				}
			}
			// A time in the future would hide that nothing has run since.
			if now := time.Now(); at.After(now) {
				at = now
			}
			sample(&last, "gruntled_last_run_timestamp_seconds", unix(at), "kind", string(of.kind),
				"result", strings.ReplaceAll(strings.ToLower(string(outcome)), " ", "_"))
		}
		// A run that was cut short says nothing about units.
		newest := slices.IndexFunc(finished, func(run finishedRun) bool {
			return run.outcome != store.WasInterrupted && run.outcome != store.NotFinished
		})
		if newest < 0 || finished[newest].outcome == store.Unknown {
			continue
		}
		if took := finished[newest].took; took != nil {
			sample(&duration, "gruntled_run_duration_seconds", took.Seconds(), "kind", string(of.kind))
		}
		if counts := finished[newest].units; counts != nil {
			for _, status := range of.statuses {
				sample(&units, "gruntled_units", float64(counts[status]), "kind", string(of.kind), "status", string(status))
			}
		}
	}
	for id := range m.runs {
		if !listed[id] {
			delete(m.runs, id)
		}
	}
	metric(out, "gruntled_last_run_timestamp_seconds", "When a run last ended with a result, or 0 if no saved run did.")
	out.Write(last.Bytes())
	metric(out, "gruntled_run_duration_seconds", "How long the last run took. Missing if that isn't known.")
	out.Write(duration.Bytes())
	metric(out, "gruntled_units", "Units of the last run by status. Missing if they aren't known.")
	out.Write(units.Bytes())
	return nil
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
