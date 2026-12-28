package queue_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/mirceanton/gruntled/internal/queue"
)

// worker records what the queue does. Everything it is given goes on until finish is called or its context is cancelled.
type worker struct {
	queue     *queue.Queue
	started   []queue.Item
	cancelled []queue.Item
	running   int
	release   chan struct{}
}

func start(t *testing.T) *worker { t.Helper(); return startWith(t, nil) }

func startWith(t *testing.T, last func(queue.Item) bool) *worker {
	t.Helper()
	w := &worker{release: make(chan struct{})}
	w.queue = queue.New(func(ctx context.Context, item queue.Item) {
		w.running++
		if w.running > 1 {
			t.Errorf("%v started while something else was running", item)
		}
		w.started = append(w.started, item)
		select {
		case <-ctx.Done():
			w.cancelled = append(w.cancelled, item)
			// Cleaning up isn't instant. Until then nothing else may start.
			<-w.release
		case <-w.release:
		}
		w.running--
	}, last)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.queue.Run(ctx, ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		close(w.release)
		<-done
	})
	return w
}

func (w *worker) add(items ...queue.Item) {
	for _, item := range items {
		w.queue.Add(item)
		synctest.Wait()
	}
}

func (w *worker) finish() {
	w.release <- struct{}{}
	synctest.Wait()
}

func (w *worker) expect(t *testing.T, what string, got []queue.Item, want ...queue.Item) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func plan(pr int, commit string) queue.Item {
	return queue.Item{Kind: queue.Plan, PR: pr, Commit: commit}
}

func apply(commit string) queue.Item { return queue.Item{Kind: queue.Apply, Commit: commit} }

var drift = queue.Item{Kind: queue.Drift}

func test(t *testing.T, name string, run func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, run) })
}

func TestOneAtATimeInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := start(t)
		w.add(plan(1, "a"), drift, plan(3, "a"), plan(2, "a"), apply("a"))
		w.expect(t, "before anything finished", w.started, plan(1, "a"))
		for range 5 {
			w.finish()
		}
		w.expect(t, "order", w.started, plan(1, "a"), apply("a"), plan(3, "a"), plan(2, "a"), drift)
		w.expect(t, "cancelled", w.cancelled)
	})
}

func TestNewerWorkReplacesQueuedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := start(t)
		w.add(apply("running"), plan(1, "old"), plan(2, "a"), plan(1, "new"), plan(1, "new"), apply("old"), apply("new"), drift, drift)
		for range 5 {
			w.finish()
		}
		// A pull request keeps its place, or one with many commits would never have its turn.
		w.expect(t, "order", w.started, apply("running"), apply("new"), plan(1, "new"), plan(2, "a"), drift)
	})
}

func TestPlanIsCancelled(t *testing.T) {
	test(t, "by a new commit", func(t *testing.T) {
		w := start(t)
		w.add(plan(1, "old"), plan(1, "new"))
		w.expect(t, "cancelled", w.cancelled, plan(1, "old"))
		w.expect(t, "started before the old plan was gone", w.started, plan(1, "old"))
		w.finish()
		w.expect(t, "started", w.started, plan(1, "old"), plan(1, "new"))
	})
	// It had its turn, and many commits in a row must not keep the others waiting.
	test(t, "and the new commit waits behind the others", func(t *testing.T) {
		w := start(t)
		w.add(plan(1, "old"), plan(2, "a"), plan(1, "new"), plan(3, "a"), plan(1, "newest"))
		for range 4 {
			w.finish()
		}
		w.expect(t, "started", w.started, plan(1, "old"), plan(2, "a"), plan(1, "newest"), plan(3, "a"))
	})
	test(t, "when it isn't kept", func(t *testing.T) {
		w := start(t)
		w.add(plan(1, "a"), plan(2, "a"), plan(3, "a"), drift, apply("a"))
		w.queue.KeepPlans(func(item queue.Item) bool { return item.PR == 3 })
		synctest.Wait()
		w.expect(t, "cancelled", w.cancelled, plan(1, "a"))
		for range 4 {
			w.finish()
		}
		w.expect(t, "started", w.started, plan(1, "a"), apply("a"), plan(3, "a"), drift)
	})
	test(t, "and wanted again before it stopped", func(t *testing.T) {
		w := start(t)
		w.add(plan(1, "a"))
		w.queue.KeepPlans(func(queue.Item) bool { return false })
		w.add(plan(1, "a"))
		w.finish()
		w.expect(t, "started", w.started, plan(1, "a"), plan(1, "a"))
	})
	test(t, "but not by other work or by itself", func(t *testing.T) {
		w := start(t)
		w.add(plan(1, "a"), plan(1, "a"), plan(2, "b"), apply("b"), drift)
		w.expect(t, "cancelled", w.cancelled)
		for range 4 {
			w.finish()
		}
		w.expect(t, "started", w.started, plan(1, "a"), apply("b"), plan(2, "b"), drift)
	})
}

func TestApplyIsNeverCancelledByNewWork(t *testing.T) {
	for _, running := range []queue.Item{apply("old"), drift} {
		test(t, fmt.Sprint(running), func(t *testing.T) {
			w := start(t)
			w.add(running, apply("new"), plan(1, "a"), plan(1, "b"), drift)
			w.queue.KeepPlans(func(queue.Item) bool { return false })
			synctest.Wait()
			w.expect(t, "cancelled", w.cancelled)
			w.finish()
			w.expect(t, "started", w.started, running, apply("new"))
		})
	}
}

// Stopping cancels everything but an apply, which has a context of its own. Nothing else starts.
func TestStopping(t *testing.T) {
	for _, item := range []queue.Item{plan(1, "a"), drift, apply("a")} {
		test(t, fmt.Sprint(item), func(t *testing.T) {
			var started []queue.Item
			cancelled, stopped, cleaned := false, false, make(chan struct{})
			q := queue.New(func(ctx context.Context, item queue.Item) {
				started = append(started, item)
				<-ctx.Done()
				cancelled = true
				<-cleaned
			}, nil)
			q.Add(item)
			ctx, stop := context.WithCancel(t.Context())
			applies, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			go func() {
				q.Run(ctx, applies)
				stopped = true
			}()
			synctest.Wait()
			q.Add(plan(2, "a"))
			q.Add(apply("b"))
			stop()
			synctest.Wait()
			if want := item.Kind != queue.Apply; cancelled != want {
				t.Errorf("cancelled: %t, want %t", cancelled, want)
			}
			interrupt()
			synctest.Wait()
			if !cancelled || stopped {
				t.Errorf("cancelled: %t, stopped before the work was gone: %t", cancelled, stopped)
			}
			close(cleaned)
			synctest.Wait()
			if !stopped || len(started) != 1 {
				t.Errorf("stopped: %t, started: %v", stopped, started)
			}
		})
	}
}

// stoppedAfter is a context that is cancelled just after the first look at it.
type stoppedAfter struct {
	context.Context
	stop func()
}

func (c stoppedAfter) Err() error {
	defer c.stop()
	return c.Context.Err()
}

// The stop can come at any moment, also when Run has just found out that there was none.
func TestStopJustBeforeAnApply(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	q := queue.New(func(context.Context, queue.Item) { t.Error("the apply started") }, nil)
	q.Add(apply("a"))
	q.Run(stoppedAfter{ctx, stop}, t.Context())
}

// A plan that may crash the server lets every other one go first, but not a drift check.
func TestLastPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWith(t, func(item queue.Item) bool { return item.PR == 2 })
		first, suspect := queue.Item{Kind: queue.Plan, PR: 1}, queue.Item{Kind: queue.Plan, PR: 2}
		later, drift := queue.Item{Kind: queue.Plan, PR: 3}, queue.Item{Kind: queue.Drift}
		w.add(first, drift, suspect, later)
		for range 3 {
			w.release <- struct{}{}
			synctest.Wait()
		}
		if want := []queue.Item{first, later, suspect, drift}; !slices.Equal(w.started, want) {
			t.Errorf("got %v, want %v", w.started, want)
		}
	})
}
