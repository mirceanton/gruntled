package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
)

// Retention says how long runs are kept after they started. A period of 0 means forever.
type Retention struct{ Applies, Others time.Duration }

func (r Retention) of(kind result.Kind) time.Duration {
	if kind == result.KindApply {
		return r.Applies
	}
	return r.Others
}

// OpenPullRequests is what GitHub said about open pull requests. The zero value says that nobody knows.
type OpenPullRequests struct {
	Known bool
	// Commits holds the newest commit of each one, also of those that are never planned.
	Commits []PullRequest
}

// Prune deletes the runs under root whose period is over, and returns how many. Readers find a run whole or not at all.
//
// These are always kept:
//   - the last run of each kind that is over, and any newer one that is still running
//   - for each open pull request, its last run and the plan of its newest commit, without which the commit would be planned
//     again. That is also the only plan that can still have to be posted.
//   - every run of a pull request, if nobody knows which ones are open
//
// It needs no free space, and never deletes anything behind a link. After an error, it still deletes what it can.
func Prune(ctx context.Context, root string, keep Retention, open OpenPullRequests, now func() time.Time) (deleted int, err error) {
	dir, err := os.OpenRoot(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	deleteLeftovers(dir)
	runs, err := OpenRuns(root, now)
	if err != nil {
		return 0, err
	}
	wanted, problems := runs.wanted(open)
	for _, id := range runs.ids {
		period := keep.of(id.kind)
		if ctx.Err() != nil {
			break
		}
		if period <= 0 || now().Sub(id.startedAt) <= period || wanted[id.name] || id.pr != 0 && !open.Known {
			continue
		}
		// A new directory would need space, so this can't do the same as Discard.
		temporary := "runs/" + temporaryPrefix + id.name
		if err := dir.Rename("runs/"+id.name, temporary); err != nil {
			problems = append(problems, err)
			continue
		}
		deleted++
		problems = append(problems, dir.RemoveAll(temporary))
	}
	return deleted, errors.Join(problems...)
}

// wanted returns the IDs of the runs that must stay, however old they are.
func (r *Runs) wanted(open OpenPullRequests) (wanted map[string]bool, problems []error) {
	wanted = make(map[string]bool)
	over := make(map[result.Kind]bool)
	latest := make(map[int]string)
	ofPR := make(map[int][]string)
	for _, id := range r.ids {
		if id.pr != 0 {
			ofPR[id.pr] = append(ofPR[id.pr], id.name)
			if latest[id.pr] == "" {
				latest[id.pr] = id.name
			}
		}
		if over[id.kind] {
			continue
		}
		wanted[id.name] = true
		// One that can't be read doesn't count as the last, so an older one is kept too.
		run, err := r.get(id)
		over[id.kind] = err == nil && run.outcome != IsRunning
	}
	for _, pr := range open.Commits {
		wanted[latest[pr.Number]] = true
		plan, err := FindPlan(r.root, pr)
		switch {
		case err != nil:
			problems = append(problems, err)
			for _, name := range ofPR[pr.Number] {
				wanted[name] = true
			}
		case plan != nil:
			wanted[plan.ID] = true
		}
	}
	return wanted, problems
}

// deleteLeftovers deletes what a killed process left behind. Another process could still use anything newer.
func deleteLeftovers(root *os.Root) {
	leftovers, _ := fs.Glob(root.FS(), "runs/"+temporaryPrefix+"*")
	for _, name := range leftovers {
		if info, err := root.Lstat(name); err == nil && time.Since(info.ModTime()) > time.Hour {
			// The next run tries again.
			_ = root.RemoveAll(name)
		}
	}
}
