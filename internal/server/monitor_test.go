package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/clock"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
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
			"gruntled_queue_length": "", "gruntled_apply_blocked": "0", duration: "", units("failed"): "",
			`gruntled_volume_full{volume="results"}`: "0", `gruntled_volume_full{volume="work"}`: "0",
			`gruntled_volume_full{volume="cache"}`: "0", `gruntled_volume_full{volume="scratch"}`: "0",
		})
		for name := range s.scrape(t) {
			// Zeros would look as if everything were fine, although this server does none of it.
			if strings.Contains(name, "drift") || strings.Contains(name, `"apply"`) {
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

// The queue is empty most of the time here, because every plan fails before it starts.
func TestCommitsThatWaitAreCountedOnce(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.expectSeries(t, map[string]string{"gruntled_queue_length": ""})
		s.finished(t, 9)
		s.open = append(s.open, forge.PullRequest{Number: 8, Head: strings.Repeat("8", 40), Base: "main", Fork: true})
		for _, digit := range []string{"1", "2", "3"} {
			head := strings.Repeat(digit, 40)
			s.open = append(s.open, forge.PullRequest{Number: int(digit[0] - '0'), Head: head, Base: "main"})
		}
		// This one waits for its next attempt.
		waits := store.PullRequest{Number: 1, Head: strings.Repeat("1", 40)}
		if err := errors.Join(s.answers.begin(waits), s.answers.failAttempt(waits, true)); err != nil {
			t.Fatal(err)
		}
		s.runFor(t, 5*time.Minute)
		for range 20 {
			sleep(7 * time.Second)
			s.expectSeries(t, map[string]string{"gruntled_queue_length": "3"})
		}
	})
}

// Nothing is left to do for any of these but the last one.
func TestCommitsThatAreDoneDoNotWait(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.config.infraSetting = "root.hcl"
		commit := func(number int) store.PullRequest {
			return store.PullRequest{Number: number, Head: strings.Repeat(fmt.Sprint(number), 40)}
		}
		for number := range 6 {
			pr := commit(number + 1)
			s.open = append(s.open, forge.PullRequest{Number: pr.Number, Head: pr.Head, Base: "main", Fork: number == 0})
		}
		s.open[1].Base = "other"
		unchangedPR, gaveUp, unsaved := commit(3), commit(4), commit(5)
		s.remember(unchangedPR.Number, func(known *record) { known.Unchanged = unchanged{unchangedPR.Head, s.config.comparison(), ""} })
		if err := s.giveUp(gaveUp, "test"); err != nil {
			t.Fatal(err)
		}
		// The server couldn't save that it gave up.
		for range result.MaxAttempts {
			if err := errors.Join(s.answers.begin(unsaved), s.answers.failAttempt(unsaved, true)); err != nil {
				t.Fatal(err)
			}
		}
		s.poll(t.Context())
		s.expectSeries(t, map[string]string{"gruntled_queue_length": "1", lastRun("failed"): seconds(s.start)})
	})
}

func TestStartedPlanDoesNotWait(t *testing.T) {
	a, b := store.PullRequest{Number: 1, Head: "a"}, store.PullRequest{Number: 2, Head: "b"}
	var waiting backlog
	expect := func(want int) {
		t.Helper()
		if got, known := waiting.len(); got != want || !known {
			t.Errorf("got %d, %t, want %d", got, known, want)
		}
	}
	waiting.set([]store.PullRequest{a, b})
	expect(2)
	waiting.start(a)
	expect(1)
	// A poll finds no finished run of it yet.
	waiting.set([]store.PullRequest{a, b})
	expect(1)
	waiting.end(a, false)
	expect(2)
	waiting.start(a)
	waiting.end(a, true)
	expect(1)
	// This poll looked for the run before it was saved. The next one didn't.
	waiting.set([]store.PullRequest{a, b})
	expect(1)
	waiting.set([]store.PullRequest{a, b})
	expect(2)
}

// changeClock gives the simulated server a clock that is set back by whatever back says.
func (s *simulation) changeClock(back *time.Duration) {
	changed := clock.Clock(func() (time.Time, time.Duration) { return time.Now().Add(-*back), time.Since(s.start) })
	s.monitor = newMonitor(s.config.pollInterval, s.config.run.Results, changed)
	s.history = store.NewHistory(s.config.run.Results, changed)
}

// Alerts on the age of the last poll must work whatever happens to the clock.
func TestLastPollWhenTheClockIsChanged(t *testing.T) {
	for _, change := range []time.Duration{time.Hour, 24 * time.Hour, -24 * time.Hour} {
		simulate(t, func(t *testing.T, s *simulation) {
			var back time.Duration
			s.changeClock(&back)
			s.monitor.pollWorked()
			back = change
			for minutes := range 180 {
				if age := time.Now().Add(-back).Sub(s.monitor.lastPoll()); age != time.Duration(minutes)*time.Minute {
					t.Fatalf("set back by %v: after %d minutes, the last poll was %v ago", change, minutes, age)
				}
				time.Sleep(time.Minute)
			}
		})
	}
}

// The newest run is the one that ended last, even if its name is older than that of another.
func TestRunsWhenTheClockIsSetBackInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		var back time.Duration
		s.changeClock(&back)
		s.save(t, store.Succeeded, result.NoChanges)
		planned := time.Now()
		s.expectSeries(t, map[string]string{lastRun("planned"): seconds(planned), units("failed"): "0", duration: "90"})
		time.Sleep(10 * time.Minute)
		back = 24 * time.Hour
		run, err := store.Start(s.config.run.Results, result.KindPlan, "c15c54e", nil, time.Now().Add(-back))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		failed := time.Now().Add(-back)
		if err := errors.Join(run.SaveResults(nil, result.Summarise(run.ID, result.KindPlan, 0, "c15c54e", terragrunt.Versions{},
			[]result.Unit{{Name: "a", Status: result.Failed}})), run.Finish(store.Failed, failed)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			s.expectSeries(t, map[string]string{units("failed"): "1", duration: "60",
				lastRun("planned"): seconds(planned.Add(-back)), lastRun("failed"): seconds(failed)})
			time.Sleep(12 * time.Hour)
		}
	})
}

// Saved times are whole seconds, and ages differ a little each time that they are worked out.
func TestRunsThatEndTogetherInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		calls := 0
		jittery := func() (time.Time, time.Duration) {
			calls++
			return time.Now(), time.Since(s.start) + time.Duration(calls)
		}
		s.history = store.NewHistory(s.config.run.Results, jittery)
		now := time.Now()
		for i, status := range []result.Status{result.NoChanges, result.Failed} {
			run, err := store.Start(s.config.run.Results, result.KindPlan, "c15c54e", nil, now.Add(time.Duration(i)*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			saved := map[result.Status]store.Status{result.NoChanges: store.Succeeded, result.Failed: store.Failed}[status]
			if err := errors.Join(run.SaveResults(nil, result.Summarise(run.ID, result.KindPlan, 0, "c15c54e", terragrunt.Versions{},
				[]result.Unit{{Name: "a", Status: status}})), run.Finish(saved, now.Add(time.Minute))); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Hour)
		s.expectSeries(t, map[string]string{units("failed"): "1", units("no_changes"): "0", duration: "59"})
	})
}

// The lock proves that nothing runs it, so nobody has to wait until another run starts.
func TestKilledRunInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		if _, err := store.Start(s.config.run.Results, result.KindPlan, "", nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		time.Sleep(time.Hour)
		s.scrape(t)
		time.Sleep(2 * time.Minute)
		s.expectSeries(t, map[string]string{lastRun("not_finished"): seconds(started)})
	})
}

func TestRunsFromTheFutureInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.save(t, store.Succeeded, result.NoChanges)
		want := seconds(time.Now())
		run, err := store.Start(s.config.run.Results, result.KindPlan, "", nil, time.Now().Add(24*time.Hour))
		if err == nil {
			err = run.Finish(store.Failed, time.Now().Add(24*time.Hour))
		}
		if err != nil {
			t.Fatal(err)
		}
		noticed := seconds(time.Now())
		// It must not look fresh each time, even when it is read again.
		for range 3 {
			s.expectSeries(t, map[string]string{lastRun("planned"): want, lastRun("failed"): "0", lastRun("unknown"): noticed, units("failed"): ""})
			time.Sleep(10 * time.Minute)
		}
	})
}

// A failure to read may pass, so it must not be remembered forever. But reading on every scrape would be too much.
func TestUnusableRunsAreReadAgainLater(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		run := s.save(t, store.Failed, result.Failed)
		file := filepath.Join(run.Dir, "summary.json")
		good, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		at := seconds(time.Now())
		if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		damaged := map[string]string{lastRun("failed"): "0", lastRun("unknown"): at, units("failed"): ""}
		s.expectSeries(t, damaged)
		if err := os.WriteFile(file, good, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		s.expectSeries(t, damaged)
		time.Sleep(5 * time.Minute)
		s.expectSeries(t, map[string]string{lastRun("failed"): at, lastRun("unknown"): "0", units("failed"): "1"})
	})
}

func TestScrapesOfAVolumeThatHangs(t *testing.T) {
	real := disk.Free
	t.Cleanup(func() { disk.Free = real })
	simulate(t, func(t *testing.T, s *simulation) {
		hanging, asked := make(chan struct{}), atomic.Int32{}
		disk.Free = func(string) (uint64, error) {
			asked.Add(1)
			<-hanging
			return disk.Low, nil
		}
		started := time.Now()
		var scrapes sync.WaitGroup
		for range 50 {
			scrapes.Go(func() {
				if w := s.request(http.MethodGet, "/metrics"); w.Code != http.StatusServiceUnavailable {
					t.Errorf("got %d", w.Code)
				}
			})
		}
		sleep(time.Second)
		if w := s.request(http.MethodGet, "/healthz"); w.Code != http.StatusOK {
			t.Errorf("got %d for the health check", w.Code)
		}
		// Nobody waits for this one any more.
		gone, leave := context.WithCancel(t.Context())
		leave()
		s.monitoring().ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(gone, http.MethodGet, "/metrics", nil))
		if waited := time.Since(started); waited != time.Second {
			t.Errorf("a request that was given up took until %v", waited)
		}
		scrapes.Wait()
		if waited := time.Since(started); waited > 10*time.Second || asked.Load() != 1 {
			t.Errorf("after %v, %d requests hang", waited, asked.Load())
		}
		close(hanging)
		synctest.Wait()
		s.scrape(t)
	})
}

// A problem that stays must not hide the details of others.
func TestUnchangedProblemIsReportedOnce(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		var log bytes.Buffer
		s.log = slog.New(slog.NewTextHandler(&log, nil))
		commit := strings.Repeat("a", 40)
		id := s.old(t, 40, 1, commit)
		record := filepath.Join(s.config.run.Results, "runs", id, "run.json")
		good, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		s.open = []forge.PullRequest{{Number: 1, Head: commit, Base: "main"}}
		damage := func(content []byte) {
			if err := os.WriteFile(record, content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		damage([]byte("{"))
		s.runFor(t, 30*time.Minute)
		sleep(10*time.Minute + time.Second)
		const kept, notPlanned = "a saved plan can't be used, so no run of its pull request is deleted", "could not update the pull request"
		count := func(want int) {
			t.Helper()
			for _, text := range []string{kept, notPlanned} {
				if n := strings.Count(log.String(), text); n != want {
					t.Errorf("%q was reported %d times, want %d:\n%s", text, n, want, &log)
				}
			}
			if strings.Contains(log.String(), "can't be read or changed") {
				t.Errorf("the reason is wrong:\n%s", &log)
			}
		}
		count(1)
		damage(good)
		sleep(5 * time.Minute)
		damage([]byte("{"))
		sleep(5 * time.Minute)
		count(2)
	})
}

// A poll or a cleanup that can't check everything doesn't mean that a problem went away.
func TestProblemIsNotRepeatedAfterAnOutage(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	for _, outage := range []string{"GitHub", "results"} {
		simulate(t, func(t *testing.T, s *simulation) {
			var log bytes.Buffer
			s.log = slog.New(slog.NewTextHandler(&log, nil))
			commit := strings.Repeat("a", 40)
			s.old(t, 40, 1, commit)
			expired := s.old(t, 41, 1, commit)
			runs := filepath.Join(s.config.run.Results, "runs")
			problem, usual := "some files in GRUNTLED_RESULTS_DIR can't be deleted", os.FileMode(0o500)
			if outage == "results" {
				// A directory that can't be read also has files that can't be deleted, so this needs another problem.
				problem, usual = "saved runs can't be read or are from another version of gruntled, so they aren't deleted", 0o700
				if err := os.WriteFile(filepath.Join(runs, expired, "run.json"), []byte(`{"attempt": "1"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			chmod := func(mode os.FileMode) {
				if err := os.Chmod(runs, mode); err != nil {
					t.Error(err)
				}
			}
			chmod(usual)
			t.Cleanup(func() { chmod(0o700) })
			polls := 0
			s.list = func() error {
				polls++
				away := polls > 10 && polls <= 15
				if outage == "results" {
					chmod(map[bool]os.FileMode{true: 0, false: usual}[away])
				} else if away {
					return forge.ErrUnavailable
				}
				return nil
			}
			s.runFor(t, 5*time.Hour)
			sleep(5*time.Hour - time.Minute)
			if polls < 25 {
				t.Fatalf("only %d polls", polls)
			}
			want := map[string]int{problem: 1}
			if outage == "results" {
				want["GRUNTLED_RESULTS_DIR can't be read"] = 1
			}
			for text, times := range want {
				if n := strings.Count(log.String(), text); n != times {
					t.Errorf("%s: %q was reported %d times, want %d:\n%s", outage, text, n, times, &log)
				}
			}
		})
	}
}

// Closing it and opening it again is new to whoever reads the log.
func TestProblemOfReopenedPullRequestIsReportedAgain(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		var log bytes.Buffer
		s.log = slog.New(slog.NewTextHandler(&log, nil))
		commit := strings.Repeat("a", 40)
		for number := range 2 {
			id := s.old(t, 40, number+1, commit)
			if err := os.WriteFile(filepath.Join(s.config.run.Results, "runs", id, "run.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		both := []forge.PullRequest{{Number: 1, Head: commit, Base: "main"}, {Number: 2, Head: commit, Base: "main"}}
		s.open = both
		s.list = func() error {
			s.open = both
			if n := len(s.lists); n > 10 && n <= 20 {
				s.open = both[:1]
			}
			return nil
		}
		s.runFor(t, time.Hour)
		sleep(59 * time.Minute)
		for number, want := range map[int]int{1: 1, 2: 2} {
			if n := strings.Count(log.String(), fmt.Sprintf(`msg="could not update the pull request" pr=%d `, number)); n != want {
				t.Errorf("the problem of %d was reported %d times, want %d:\n%s", number, n, want, &log)
			}
		}
		if len(s.pollProblems) != 2 {
			t.Errorf("%d problems are remembered", len(s.pollProblems))
		}
	})
}

// Polls go on while a cleanup takes long, and it must hear of all of them.
func TestListsDuringALongCleanup(t *testing.T) {
	var lists recentLists
	one := []store.PullRequest{{Number: 1, Head: strings.Repeat("a", 40)}}
	for i, step := range []struct {
		open          []store.PullRequest
		worked, known bool
		commits       int
	}{
		{nil, true, false, 0}, {one, true, false, 1}, {nil, false, false, 1}, {nil, true, true, 1}, {nil, true, true, 1}, {nil, true, true, 0},
	} {
		if got := lists.add(step.open, step.worked); got.Known != step.known || len(got.Commits) != step.commits {
			t.Errorf("step %d: got %+v", i, got)
		}
	}
	simulate(t, func(t *testing.T, s *simulation) {
		s.old(t, 1, 2, strings.Repeat("a", 40))
		s.list = func() error {
			s.open = nil
			if len(s.lists) == 4 {
				s.open = []forge.PullRequest{{Number: 1, Head: strings.Repeat("a", 40)}}
			}
			return nil
		}
		// Nothing takes what the polls found.
		for range 5 {
			s.poll(t.Context())
			replace(s.unposted, nil)
		}
		if open := <-s.polled; !open.Known || len(open.Commits) != 1 {
			t.Errorf("got %+v", open)
		}
	})
}

// GitHub can leave a pull request out of a long list by mistake.
func TestOneListIsNotEnoughToDelete(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		commit := strings.Repeat("a", 40)
		s.old(t, 1, 2, commit)
		id := s.old(t, 40, 1, commit)
		listed := []forge.PullRequest{{Number: 1, Head: commit, Base: "main"}}
		// The first lists of a server lack it, and later every third has it.
		s.list = func() error {
			s.open = nil
			// There is a poll each minute, and other lists before posts.
			n := int(time.Since(s.start)/time.Minute) + 1
			if n > 60 && n < 120 || n%3 == 0 {
				s.open = listed
			}
			if n > 120 {
				s.open = nil
			}
			return nil
		}
		s.runFor(t, 4*time.Hour)
		sleep(2*time.Hour - time.Second)
		if !slices.Contains(s.ids(t), id) {
			t.Error("the run of an open pull request was deleted")
		}
		sleep(time.Hour)
		if slices.Contains(s.ids(t), id) {
			t.Error("the run of a closed pull request is still there")
		}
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
	var ids []string
	for run := range runs.Of(0, result.KindPlan) {
		ids = append(ids, run.ID)
	}
	return ids
}

func TestOldRunsAreDeletedOnlyWhenPullRequestsAreKnown(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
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

// An apply that a block kept from starting must not hide the one before it.
func TestBlockedAppliesInTheMetrics(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.config.applyOnPush, s.config.retry = true, run.Retry{Attempts: 1, First: time.Minute, Longest: time.Minute}
		s.applies = newApplies(s.config)
		attempt := func(number int, status store.Status) time.Time {
			t.Helper()
			run, err := store.Start(s.config.run.Results, result.KindApply, "c15c54e", nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			run.SetAttempt(number)
			time.Sleep(time.Duration(number) * time.Minute)
			if status == store.Failed {
				run.MarkUnsaved()
				unit := []result.Unit{{Name: "secret-unit", Status: result.Failed}}
				err = run.SaveResults(nil, result.Summarise(run.ID, result.KindApply, 0, "c15c54e", terragrunt.Versions{}, unit))
			}
			if err := errors.Join(err, run.Finish(status, time.Now())); err != nil {
				t.Fatal(err)
			}
			return time.Now()
		}
		attempt(1, store.Failed)
		failed := attempt(2, store.Failed)
		blocked := attempt(3, store.RunBlocked)
		last := func(outcome string) string {
			return fmt.Sprintf(`gruntled_last_run_timestamp_seconds{kind="apply",result=%q}`, outcome)
		}
		s.expectSeries(t, map[string]string{
			last("applied"): "0", last("failed"): seconds(failed), last("blocked"): seconds(blocked), last("unknown"): "0",
			`gruntled_run_duration_seconds{kind="apply"}`: "120", `gruntled_units{kind="apply",status="failed"}`: "1",
		})
	})
}

// The CLI keeps its blocks in a directory with the name of the file that says that gruntled created the rest.
func TestWorkDirectoryWithBlocks(t *testing.T) {
	c := config{workDir: t.TempDir()}
	if err := block.Add(filepath.Join(c.workDir, block.OwnDir), block.Block{Dir: c.workDir}); err != nil {
		t.Fatal(err)
	}
	if err := c.claim(); !errors.Is(err, errForeign) {
		t.Errorf("got error %v, want one about someone else's files", err)
	}
	if blocks, err := block.List(filepath.Join(c.workDir, block.OwnDir)); err != nil || len(blocks) != 1 {
		t.Errorf("got blocks %+v and error %v", blocks, err)
	}
}

// GitHub must not link to a run that is gone.
func TestRunsThatGitHubLinksToAreKept(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
		// The newest commit of 1 has no result yet, and its comment still shows one from before the last run. 2 was given up.
		linked, unlinked := s.old(t, 60, 1, a), s.old(t, 50, 1, b)
		last := s.old(t, 40, 1, b)
		gaveUp := store.PullRequest{Number: 2, Head: b}
		at := time.Now().Add(-45 * 24 * time.Hour)
		run, err := store.Start(s.config.run.Results, result.KindPlan, "", &gaveUp, at)
		if err != nil {
			t.Fatal(err)
		}
		run.SetNotPlanned(result.GaveUp)
		if err := errors.Join(run.MarkPosted(at), run.Finish(store.Failed, at)); err != nil {
			t.Fatal(err)
		}
		// So this isn't the only one that failed.
		later := s.old(t, 35, 2, a)
		s.remember(1, func(known *record) { known.Comment = shown{Head: a, Answer: linked} })
		s.remember(2, func(known *record) { known.Comment = shown{Head: b, Answer: run.ID} })
		s.open = []forge.PullRequest{{Number: 1, Head: c, Base: "main"}, {Number: 2, Head: b, Base: "main"}}
		s.runFor(t, 10*time.Minute)
		sleep(9 * time.Minute)
		if got := s.ids(t); !slices.Equal(got, []string{later, last, run.ID, linked}) {
			t.Errorf("got %v, without %s", got, unlinked)
		}
	})
}

// While the server waits for an apply before it stops, nothing polls. A restart would only cut the apply short.
func TestHealthyWhileStopping(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		time.Sleep(time.Hour)
		if s.monitor.healthy() {
			t.Error("a server that never polls is healthy")
		}
		s.runFor(t, time.Minute)
		sleep(time.Hour)
		if !s.monitor.healthy() {
			t.Error("a server that stops is unhealthy")
		}
	})
}
