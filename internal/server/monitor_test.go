package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/queue"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

func (s *simulation) request(method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.monitoring().ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// restarted returns another server on the same volume.
func (s *simulation) restarted() *simulation {
	return &simulation{server: newServer(s.config, s, slog.New(slog.DiscardHandler)), start: s.start}
}

// scrape returns the value of each series.
func (s *simulation) scrape(t *testing.T) map[string]string {
	t.Helper()
	w := s.request(http.MethodGet, "/metrics")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("got %d %v\n%s", w.Code, w.Header(), w.Body)
	}
	series := make(map[string]string)
	for line := range strings.Lines(w.Body.String()) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if _, twice := series[name]; twice {
			t.Errorf("%s is there twice", name)
		}
		series[name] = value
	}
	return series
}

// expectSeries compares some series. An empty value means that the series must be missing.
func (s *simulation) expectSeries(t *testing.T, want map[string]string) {
	t.Helper()
	got := s.scrape(t)
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s is %q, want %q", name, got[name], value)
		}
	}
}

func seconds(t time.Time) string { return fmt.Sprint(float64(t.Unix())) }

// save saves a plan that starts now and takes 90 seconds. units are statuses.
func (s *simulation) save(t *testing.T, status store.Status, units ...result.Status) *store.Run {
	t.Helper()
	run, err := store.Start(s.config.run.Results, result.KindPlan, "c15c54e", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(90 * time.Second)
	var classified []result.Unit
	for i, status := range units {
		unit := result.Unit{Name: fmt.Sprintf("secret-unit-%d", i), Status: status}
		if status == result.Changes {
			unit.Counts.Create = 1
		}
		classified = append(classified, unit)
	}
	if len(units) > 0 {
		err = run.SaveResults(nil, result.Summarise(run.ID, result.KindPlan, 0, "c15c54e", terragrunt.Versions{}, classified))
	}
	if err := errors.Join(err, run.Finish(status, time.Now())); err != nil {
		t.Fatal(err)
	}
	return run
}

const (
	lastPoll = "gruntled_last_successful_poll_timestamp_seconds"
	duration = `gruntled_run_duration_seconds{kind="plan"}`
)

func lastRun(outcome string) string {
	return fmt.Sprintf("gruntled_last_run_timestamp_seconds{kind=%q,result=%q}", "plan", outcome)
}

func units(status string) string {
	return fmt.Sprintf("gruntled_units{kind=%q,status=%q}", "plan", status)
}

func TestMetricsBeforeAnythingHappened(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.expectSeries(t, map[string]string{
			// Never is so long ago that alerts see it.
			lastPoll: "0", lastRun("planned"): "0", lastRun("failed"): "0", lastRun("unknown"): "0",
			"gruntled_queue_length": "0", duration: "", units("failed"): "",
			`gruntled_volume_full{volume="results"}`: "0", `gruntled_volume_full{volume="work"}`: "0",
			`gruntled_volume_full{volume="cache"}`: "0", `gruntled_volume_full{volume="scratch"}`: "0",
		})
		for name := range s.scrape(t) {
			// Zeros would look as if everything were fine, although nothing does any of this yet.
			if strings.Contains(name, "drift") || strings.Contains(name, "apply") {
				t.Errorf("there is a metric for a feature that doesn't exist: %s", name)
			}
		}
	})
}

func TestMetricsOfRuns(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.save(t, store.Succeeded, result.NoChanges, result.Changes, result.Changes)
		planned := time.Now()
		want := map[string]string{
			lastRun("planned"): seconds(planned), lastRun("failed"): "0", duration: "90",
			units("no_changes"): "1", units("changes"): "2", units("failed"): "0", units("blocked"): "0", units("unknown"): "0",
		}
		s.expectSeries(t, want)

		// One that runs isn't over, and one that was cancelled says nothing about units.
		if _, err := store.Start(s.config.run.Results, result.KindPlan, "", nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		s.expectSeries(t, want)
		started := time.Now()
		time.Sleep(time.Minute)
		s.save(t, store.Interrupted)
		want[lastRun("interrupted")] = seconds(time.Now())
		// The one that was running can't have ended normally, because only one runs at a time.
		want[lastRun("not_finished")] = seconds(started)
		s.expectSeries(t, want)

		time.Sleep(time.Minute)
		s.save(t, store.Failed, result.Failed, result.Blocked, result.Unknown)
		failed := time.Now()
		want = map[string]string{
			lastRun("planned"): seconds(planned), lastRun("failed"): seconds(failed),
			units("changes"): "0", units("failed"): "1", units("blocked"): "1", units("unknown"): "1",
		}
		s.expectSeries(t, want)
		// A restart changes nothing.
		s.restarted().expectSeries(t, want)

		text := s.request(http.MethodGet, "/metrics").Body.String()
		if strings.Contains(text, "secret-unit") || strings.Contains(text, "c15c54e") {
			t.Errorf("the metrics contain private data:\n%s", text)
		}
	})
}

// None of these may look like a good plan, or repeat the units of an older one.
func TestMetricsOfRunsThatCannotBeUsed(t *testing.T) {
	for name, damage := range map[string]func(run *store.Run) error{
		"no record":  func(run *store.Run) error { return os.Remove(filepath.Join(run.Dir, "run.json")) },
		"no summary": func(run *store.Run) error { return os.Remove(filepath.Join(run.Dir, "summary.json")) },
		"damaged summary": func(run *store.Run) error {
			return os.WriteFile(filepath.Join(run.Dir, "summary.json"), []byte("{"), 0o600)
		},
		"different summary": func(run *store.Run) error { return run.SaveResults(nil, result.PublicSummary{}) },
	} {
		t.Run(name, func(t *testing.T) {
			simulate(t, func(t *testing.T, s *simulation) {
				s.save(t, store.Succeeded, result.NoChanges)
				good := time.Now()
				time.Sleep(time.Minute)
				if err := damage(s.save(t, store.Succeeded, result.NoChanges)); err != nil {
					t.Fatal(err)
				}
				s.expectSeries(t, map[string]string{lastRun("planned"): seconds(good), units("failed"): "", units("no_changes"): "", duration: ""})
				if at := s.scrape(t)[lastRun("unknown")]; at == "0" {
					t.Error("the unknown run isn't mentioned")
				}
			})
		})
	}
}

func TestMetricsWhenRunsCannotBeListed(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		if err := os.WriteFile(filepath.Join(s.config.run.Results, "runs"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		w := s.request(http.MethodGet, "/metrics")
		if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "gruntled_") {
			t.Errorf("got %d %s", w.Code, w.Body)
		}
	})
}

func TestVolumesInTheMetrics(t *testing.T) {
	real := disk.Free
	t.Cleanup(func() { disk.Free = real })
	simulate(t, func(t *testing.T, s *simulation) {
		s.config.cacheDir = t.TempDir()
		s.config.run.Scratch = filepath.Join(t.TempDir(), "not", "there", "yet")
		disk.Free = func(dir string) (uint64, error) {
			switch dir {
			case s.config.workDir:
				return disk.Low - 1, nil
			case s.config.cacheDir:
				return 0, errors.New("private text")
			}
			return disk.Low, nil
		}
		s.expectSeries(t, map[string]string{
			`gruntled_volume_full{volume="work"}`: "1", `gruntled_volume_full{volume="cache"}`: "1",
			`gruntled_volume_full{volume="scratch"}`: "0", `gruntled_volume_full{volume="results"}`: "0",
		})
	})
}

func TestQueueInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		for number := range 3 {
			s.queue.Add(queue.Item{Kind: queue.Plan, PR: number + 1, Commit: "abc"})
		}
		s.expectSeries(t, map[string]string{"gruntled_queue_length": "3"})
	})
}

// GitHub being away for long is no reason to restart the server, but it must be visible.
func TestPollsInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.list = func() error {
			if time.Since(s.start) > 10*time.Minute {
				return forge.ErrUnavailable
			}
			return nil
		}
		s.runFor(t, 24*time.Hour)
		sleep(5*time.Minute + time.Second)
		s.expectSeries(t, map[string]string{lastPoll: seconds(s.start.Add(5 * time.Minute))})
		for range 20 {
			sleep(time.Hour)
			if w := s.request(http.MethodGet, "/healthz"); w.Code != http.StatusOK {
				t.Fatalf("after %v: got %d", time.Since(s.start), w.Code)
			}
		}
		want := map[string]string{lastPoll: seconds(s.start.Add(10 * time.Minute))}
		s.expectSeries(t, want)
		// A new server knows it from the disk, unless that can't be right.
		s.restarted().expectSeries(t, want)
		if err := store.SaveServerStatus(s.config.run.Results, store.ServerStatus{PolledAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		s.restarted().expectSeries(t, map[string]string{lastPoll: "0"})
	})
}

func TestStuckServerIsNotHealthy(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.list = func() error {
			time.Sleep(2 * time.Hour)
			return nil
		}
		s.runFor(t, time.Hour)
		sleep(30 * time.Minute)
		if w := s.request(http.MethodGet, "/healthz"); w.Code != http.StatusOK {
			t.Errorf("got %d too early", w.Code)
		}
		sleep(10 * time.Minute)
		if w := s.request(http.MethodGet, "/healthz"); w.Code != http.StatusServiceUnavailable {
			t.Errorf("got %d", w.Code)
		}
		time.Sleep(3 * time.Hour)
	})
}

func TestOnlyMetricsAndHealthAreServed(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		run := s.save(t, store.Failed, result.Failed)
		for _, path := range []string{"/", "/runs", "/runs/" + run.ID, "/runs/" + run.ID + "/run.json", "/status.json", "/debug/pprof/", "/metrics/x"} {
			if w := s.request(http.MethodGet, path); w.Code != http.StatusNotFound {
				t.Errorf("%s: got %d %s", path, w.Code, w.Body)
			}
		}
		if w := s.request(http.MethodPost, "/metrics"); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("got %d for a POST", w.Code)
		}
	})
}

// old saves a plan of a pull request that ended some days ago.
func (s *simulation) old(t *testing.T, days, number int, commit string) string {
	t.Helper()
	at := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	run, err := store.Start(s.config.run.Results, result.KindPlan, commit[:7], &store.PullRequest{Number: number, Head: commit}, at)
	if err == nil {
		err = errors.Join(run.MarkPosted(at), run.Finish(store.Succeeded, at))
	}
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (s *simulation) ids(t *testing.T) []string {
	t.Helper()
	runs, err := store.OpenRuns(s.config.run.Results, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return runs.IDs(result.KindPlan)
}

func TestOldRunsAreDeletedOnlyWhenPullRequestsAreKnown(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.config.retention = store.Retention{Applies: 90 * 24 * time.Hour, Others: 30 * 24 * time.Hour}
		a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
		s.old(t, 60, 1, a)
		planned, closed := s.old(t, 50, 1, b), s.old(t, 40, 2, a)
		fork, last := s.old(t, 35, 3, a), s.old(t, 1, 4, a)
		// Forks get no plans, but this one may have been a branch of the repo before.
		s.open = []forge.PullRequest{{Number: 1, Head: b, Base: "main"}, {Number: 3, Head: a, Base: "main", Fork: true}}
		s.list = func() error {
			if time.Since(s.start) < time.Hour {
				return forge.ErrUnavailable
			}
			return nil
		}
		s.runFor(t, 3*time.Hour)
		sleep(59 * time.Minute)
		if got := s.ids(t); len(got) != 5 {
			t.Errorf("runs were deleted while GitHub was unavailable, left: %v", got)
		}
		sleep(time.Hour)
		if got := s.ids(t); !slices.Equal(got, []string{last, fork, planned}) {
			t.Errorf("got %v, without %s", got, closed)
		}
	})
}
