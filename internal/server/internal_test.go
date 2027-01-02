package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/queue"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
)

// If something queued these by mistake, they must not run as a plan. A server that doesn't apply has no use for the first two either.
func TestUnknownKindsAreRefused(t *testing.T) {
	for _, kind := range []queue.Kind{queue.Apply, queue.Drift, 99} {
		var log bytes.Buffer
		s := &server{log: slog.New(slog.NewTextHandler(&log, nil))}
		s.config.workDir, s.config.run.Results = t.TempDir(), t.TempDir()
		s.config.secretsDir = t.TempDir()
		s.do(t.Context(), queue.Item{Kind: kind})
		if got := log.String(); strings.Contains(got, "msg=planning") || !strings.Contains(got, "can't do this kind of work") {
			t.Errorf("kind %d: got log %q", kind, got)
		}
	}
}

// The server must not start if the lock wouldn't stop another one.
func TestLockThatDoesNothing(t *testing.T) {
	realFlock, realFileSystem := flock, fileSystem
	t.Cleanup(func() { flock, fileSystem = realFlock, realFileSystem })
	for _, test := range []struct {
		name       string
		flock      func(int, int) error
		fileSystem func(string) (uint64, error)
		want       error
	}{
		{"real lock", realFlock, realFileSystem, nil},
		{"Docker Desktop", realFlock, func(string) (uint64, error) { return 0x6a656a63, nil }, errLockIsUnsafe},
		{"lock that is granted twice", func(int, int) error { return nil }, realFileSystem, errLockIsUnsafe},
		{"no locks", func(int, int) error { return syscall.ENOTSUP }, realFileSystem, errLockFailed},
		{"unknown file system", realFlock, func(string) (uint64, error) { return 0, syscall.EIO }, errLockFailed},
	} {
		flock, fileSystem = test.flock, test.fileSystem
		unlock, err := config{stateDir: t.TempDir()}.lock()
		if !errors.Is(err, test.want) || (unlock == nil) != (err != nil) {
			t.Errorf("%s: got error %v, want %v", test.name, err, test.want)
		}
		if unlock != nil {
			unlock()
		}
	}
}

// simulation is a server in simulated time, with a GitHub that does what a test wants. It polls every minute and has
// nothing to plan, only results to post.
type simulation struct {
	*server
	start time.Time

	mu   sync.Mutex
	open []forge.PullRequest
	// list and post answer requests. nil means that they work.
	list func() error
	post func(commit string) error
	// lists, posts and comments say when each request arrived.
	lists    []time.Duration
	posts    map[string][]time.Duration
	comments map[int][]time.Duration
}

func simulate(t *testing.T, test func(t *testing.T, s *simulation)) {
	t.Helper()
	config := config{branch: "main", pollInterval: time.Minute, workDir: t.TempDir(), stateDir: t.TempDir(), requestsDir: t.TempDir(),
		retention: store.Retention{Applies: 90 * 24 * time.Hour, Others: 30 * 24 * time.Hour}}
	config.run.Results = t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := &simulation{start: time.Now(), posts: map[string][]time.Duration{}, comments: map[int][]time.Duration{}}
		s.server = newServer(config, s, slog.New(slog.DiscardHandler))
		test(t, s)
	})
}

// finished opens a pull request whose plan is done but not posted.
func (s *simulation) finished(t *testing.T, number int) (commit string) {
	t.Helper()
	pr := store.PullRequest{Number: number, Head: strings.Repeat(fmt.Sprint(number), 40)}
	run, err := store.Start(s.config.run.Results, result.KindPlan, pr.Head[:7], &pr, time.Now())
	if err == nil {
		err = run.Finish(store.Succeeded, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = append(s.open, forge.PullRequest{Number: number, Head: pr.Head, Base: "main"})
	return pr.Head
}

// runFor lets the server run for a while in the background.
func (s *simulation) runFor(t *testing.T, during time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), during)
	go func() {
		defer cancel()
		s.run(ctx)
	}()
	t.Cleanup(func() { <-ctx.Done(); synctest.Wait() })
}

// The private UI must know when polling stops, even while results are still being posted.
func TestOnlyPollsSaveTheStatus(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.finished(t, 1)
		s.finished(t, 2)
		s.open = append(s.open, forge.PullRequest{Number: 3, Title: "Fork", Head: strings.Repeat("3", 40), Base: "main", Fork: true})
		s.post = func(string) error {
			time.Sleep(20 * time.Second)
			return nil
		}
		s.runFor(t, 90*time.Second)
		for _, want := range []struct {
			lists  int
			polled time.Duration
		}{{4, 0}, {6, time.Minute}} {
			// The first time is after the lists before the first comment and the second check, and the second time after the next poll.
			time.Sleep(time.Until(s.start.Add(want.polled + 25*time.Second)))
			synctest.Wait()
			status, err := store.ReadServerStatus(s.config.run.Results)
			if err != nil || status == nil {
				t.Fatalf("got %v, %v", status, err)
			}
			if polled := status.PolledAt.Sub(s.start); polled != want.polled || len(s.listed()) != want.lists {
				t.Errorf("the status is from %v after %d lists, want %v after %d", polled, len(s.listed()), want.polled, want.lists)
			}
			if len(status.PullRequests) != 3 || status.PullRequests[2].Skipped != result.Fork || status.PollInterval != 60 {
				t.Errorf("got %+v", status)
			}
		}
	})
}

func (s *simulation) ListPullRequests(context.Context) ([]forge.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists = append(s.lists, time.Since(s.start))
	if s.list != nil {
		if err := s.list(); err != nil {
			return nil, err
		}
	}
	return slices.Clone(s.open), nil
}

func (s *simulation) RetryComments(context.Context, time.Time) ([]forge.RetryComment, time.Time, error) {
	return nil, time.Time{}, nil
}

func (s *simulation) CanPush(context.Context, string) (bool, error) {
	return false, errors.New("not in this simulation")
}

func (s *simulation) BranchHead(context.Context, string) (string, error) {
	return "", errors.New("not in this simulation")
}

func (s *simulation) FetchHead(context.Context, string) (string, error) {
	return "", errors.New("not in this simulation")
}

func (s *simulation) FetchBranch(context.Context, string, string) error {
	return errors.New("not in this simulation")
}

func (s *simulation) Fetch(context.Context, string, string, string) error {
	return errors.New("unexpected fetch")
}

func (s *simulation) SetCheck(_ context.Context, commit string, _ result.PublicSummary) (bool, error) {
	s.mu.Lock()
	s.posts[commit] = append(s.posts[commit], time.Since(s.start))
	s.mu.Unlock()
	if s.post == nil {
		return true, nil
	}
	err := s.post(commit)
	return err == nil, err
}

func (s *simulation) UpsertComment(_ context.Context, summary result.PublicSummary) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments[summary.PR] = append(s.comments[summary.PR], time.Since(s.start))
	return true, nil
}

func (s *simulation) UpsertDriftIssue(context.Context, result.PublicSummary) error {
	return errors.New("not in this simulation")
}

func (s *simulation) CloseDriftIssue(context.Context) error {
	return errors.New("not in this simulation")
}

// listed returns when the server has listed pull requests. Unlike the fields, it can be used while the server runs.
func (s *simulation) listed() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lists)
}

// posted returns when the server has posted a commit's result. It can be used while the server runs too.
func (s *simulation) posted(commit string) []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.posts[commit])
}

// sleep lets time pass and waits until everything that happens by then is done.
func sleep(during time.Duration) {
	time.Sleep(during)
	synctest.Wait()
}

func minutes(numbers ...int) (times []time.Duration) {
	for _, n := range numbers {
		times = append(times, time.Duration(n)*time.Minute)
	}
	return times
}

func TestPollingBacksOffWhenListsFail(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.list = func() error {
			if time.Since(s.start) < 40*time.Minute {
				return forge.ErrUnavailable
			}
			return nil
		}
		s.runFor(t, 47*time.Minute+time.Second)
		// A plan that ends makes the server poll, but changes nothing about the waits.
		time.Sleep(time.Minute)
		s.pollNow()
		time.Sleep(2 * time.Minute)
		s.pollNow()
		sleep(45 * time.Minute)
		if want := minutes(0, 1, 2, 3, 6, 14, 29, 44, 45, 46, 47); !slices.Equal(s.listed(), want) {
			t.Errorf("listed pull requests after %v, want %v", s.listed(), want)
		}
	})
}

func TestEachResultIsRetriedOnItsOwn(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		refused, second, third := s.finished(t, 1), s.finished(t, 2), s.finished(t, 3)
		s.post = func(commit string) error {
			if commit == refused {
				return forge.ErrUnavailable
			}
			return nil
		}
		s.runFor(t, 50*time.Minute+time.Second)
		sleep(51 * time.Minute)
		for commit, want := range map[string][]time.Duration{
			refused: minutes(0, 1, 3, 7, 15, 30, 45), second: minutes(0), third: minutes(0),
		} {
			if got := s.posted(commit); !slices.Equal(got, want) {
				t.Errorf("posted %s after %v, want %v", commit[:1], got, want)
			}
		}
		// The comment doesn't wait for a check that is refused.
		if want := map[int][]time.Duration{1: minutes(0), 2: minutes(0), 3: minutes(0)}; !maps.EqualFunc(s.comments, want, slices.Equal) {
			t.Errorf("commented after %v, want %v", s.comments, want)
		}
		// One for each poll, one for each check and one for each comment.
		if len(s.listed()) != 51+9+3 {
			t.Errorf("listed pull requests %d times: %v", len(s.listed()), s.listed())
		}
	})
}

func TestNewResultGoesBeforeRetries(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		for number := range 6 {
			s.finished(t, number+1)
		}
		s.post = func(commit string) error {
			if commit[0] == '9' {
				return nil
			}
			time.Sleep(30 * time.Second)
			return forge.ErrUnavailable
		}
		s.runFor(t, 30*time.Minute)
		time.Sleep(20*time.Minute + time.Second)
		opened := time.Since(s.start)
		added := s.finished(t, 9)
		s.pollNow()
		sleep(9 * time.Minute)
		// At most one post was under way.
		if posts := s.posted(added); len(posts) != 1 || posts[0]-opened > 30*time.Second {
			t.Errorf("the result of %v was posted after %v", opened, posts)
		}
	})
}

func TestOutdatedResultIsNotPosted(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		s.finished(t, 1)
		outdated := s.finished(t, 2)
		// The second pull request is changed to target another branch while the first result is being posted.
		s.post = func(string) error {
			time.Sleep(10 * time.Second)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.open[1].Base = "other"
			return nil
		}
		s.runFor(t, 5*time.Minute)
		sleep(6 * time.Minute)
		if posts := s.posted(outdated); len(posts) > 0 {
			t.Errorf("the outdated result was posted after %v", posts)
		}
	})
}

// Nobody lists pull requests before a post about a fork, so only the post itself can notice that GitHub is gone.
func TestOutageStopsPostsToForks(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		for number := range 5 {
			s.open = append(s.open, forge.PullRequest{Number: number + 1, Head: strings.Repeat(fmt.Sprint(number+1), 40), Base: "main", Fork: true})
		}
		s.post = func(string) error { return forge.ErrUnavailable }
		s.runFor(t, 30*time.Second)
		sleep(time.Minute)
		posts := 0
		for _, pr := range s.open {
			posts += len(s.posted(pr.Head))
		}
		if posts != 1 {
			t.Errorf("GitHub got %d requests during an outage, want 1", posts)
		}
	})
}

// The next poll hands the result over again. The list says nothing about it, so it doesn't have to wait longer.
func TestListThatFailsDuringPosting(t *testing.T) {
	simulate(t, func(t *testing.T, s *simulation) {
		commit := s.finished(t, 1)
		// These are the ones that posting asks for. Polls ask for the others. The lock is held here.
		s.list = func() error {
			if n := len(s.lists); n == 2 || n == 4 {
				return forge.ErrUnavailable
			}
			return nil
		}
		s.runFor(t, 3*time.Minute)
		sleep(4 * time.Minute)
		if got := s.posted(commit); !slices.Equal(got, minutes(2)) {
			t.Errorf("posted after %v, want 2m", got)
		}
	})
}

// A poll can look for a commit's plan just before it is saved, and queue it just after.
func TestCommitIsNotPlannedAgain(t *testing.T) {
	for _, finished := range []bool{true, false} {
		var log bytes.Buffer
		c := config{pollInterval: time.Minute, runTimeout: time.Minute, workDir: t.TempDir(), secretsDir: t.TempDir(), stateDir: t.TempDir(), requestsDir: t.TempDir()}
		c.run.Results = t.TempDir()
		s := newServer(c, nil, slog.New(slog.NewTextHandler(&log, nil)))
		pr := store.PullRequest{Number: 1, Head: strings.Repeat("a", 40)}
		if finished {
			run, err := store.Start(c.run.Results, result.KindPlan, pr.Head[:7], &pr, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := run.Finish(store.Succeeded, time.Now()); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := s.answers.failAttempt(pr, true); err != nil {
				t.Fatal(err)
			}
		}
		s.do(t.Context(), queue.Item{Kind: queue.Plan, PR: pr.Number, Commit: pr.Head})
		if log.Len() > 0 {
			t.Errorf("finished: %t: the server did something:\n%s", finished, &log)
		}
	}
}

// Each of these settings can turn a commit without infrastructure files into one that has some.
func TestUnchangedDependsOnEverySetting(t *testing.T) {
	pr := store.PullRequest{Number: 1, Head: "a"}
	base := config{branch: "main", infraSetting: "root.hcl", run: run.Config{WorkingDir: "infrastructure"}}
	known, err := loadAnswers(t.TempDir(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{config: base, answers: known}
	s.remember(1, func(known *record) { known.Unchanged = unchanged{"a", base.comparison(), ""} })
	if !s.unchanged(pr) {
		t.Error("the answer was forgotten")
	}
	for name, change := range map[string]func(*config){
		"branch":            func(c *config) { c.branch = "other" },
		"working directory": func(c *config) { c.run.WorkingDir = "live" },
		"paths":             func(c *config) { c.infraSetting = "live/**" },
	} {
		s.config = base
		change(&s.config)
		if s.unchanged(pr) {
			t.Errorf("the answer is still used with another %s", name)
		}
	}
}
