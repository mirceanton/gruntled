package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
)

// Retention says how long runs are kept after they started.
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
	// Commits holds the newest commit of each one, also of those that are never planned. One that changed recently can be
	// there twice.
	Commits []PullRequest
}

// Prune deletes the runs whose period is over, and returns how many. Readers find a run whole or not at all.
//
// These are always kept:
//   - the last run of each kind with each outcome. So one that is running stays, and so does everything that the UI and the
//     metrics say about last runs.
//   - for each open pull request, its last run and the plan of its newest commit, without which the commit would be planned
//     again. That is also the only plan that can still have to be posted.
//   - every run of a pull request, if nobody knows which ones are open
//
// It needs no free space, and never deletes anything behind a link. After an error, it still deletes what it can. What it
// can't delete is an error each time.
func (h *History) Prune(ctx context.Context, keep Retention, open OpenPullRequests) (deleted int, err error) {
	if keep.Applies <= 0 || keep.Others <= 0 {
		return 0, errors.New("a period is missing")
	}
	root, err := os.OpenRoot(h.root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, reason.Wrap("GRUNTLED_RESULTS_DIR can't be read", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	// This fails if it is a link out of the results directory.
	if _, err := root.Stat("runs"); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, reason.Wrap("runs in GRUNTLED_RESULTS_DIR can't be used, or links to another place", err)
	}
	var problems []error
	if err := deleteLeftovers(root); err != nil {
		problems = append(problems, reason.Wrap("some files in GRUNTLED_RESULTS_DIR can't be deleted", err))
	}
	runs, err := h.open()
	if err != nil {
		return 0, reason.Wrap("GRUNTLED_RESULTS_DIR can't be read", err)
	}
	wanted, unreadable := h.wanted(runs, open)
	problems = append(problems, unreadable...)
	for _, id := range runs.ids {
		if ctx.Err() != nil {
			break
		}
		if h.now().Sub(id.startedAt) <= keep.of(id.kind) || wanted[id.name] || id.pr != 0 && !open.Known {
			continue
		}
		// A new directory would need space, so this can't do the same as Discard.
		temporary := "runs/" + temporaryPrefix + id.name
		err := root.Rename("runs/"+id.name, temporary)
		if err == nil {
			err = removeAll(root, temporary)
		}
		if err != nil {
			problems = append(problems, reason.Wrap("some files in GRUNTLED_RESULTS_DIR can't be deleted", err))
			continue
		}
		deleted++
	}
	return deleted, errors.Join(problems...)
}

// wanted returns the IDs of the runs that must stay, however old they are.
func (h *History) wanted(runs *Runs, open OpenPullRequests) (wanted map[string]bool, problems []error) {
	type group struct {
		kind    result.Kind
		outcome Outcome
	}
	wanted = make(map[string]bool)
	found := make(map[group]bool)
	ofPR := make(map[int][]string)
	for _, id := range runs.ids {
		if id.pr != 0 {
			ofPR[id.pr] = append(ofPR[id.pr], id.name)
		}
		digest, err := h.digest(runs, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			wanted[id.name] = true
			problems = append(problems, reason.Wrap("a saved run can't be read, so it isn't deleted", err))
			continue
		}
		if g := (group{id.kind, digest.Outcome}); !found[g] {
			found[g], wanted[id.name] = true, true
		}
	}
	for _, pr := range open.Commits {
		names := ofPR[pr.Number]
		if len(names) == 0 {
			continue
		}
		wanted[names[0]] = true
		plan, err := FindPlan(h.root, pr)
		switch {
		case err != nil:
			problems = append(problems, reason.Wrap("a saved plan is damaged, so no run of its pull request is deleted", err))
			for _, name := range names {
				wanted[name] = true
			}
		case plan != nil:
			wanted[plan.ID] = true
		}
	}
	return wanted, problems
}

// deleteLeftovers deletes what a killed process left behind, and what couldn't be deleted before. Another process could still
// use anything else that is new.
func deleteLeftovers(root *os.Root) error {
	entries, err := fs.ReadDir(root.FS(), "runs")
	if err != nil {
		return err
	}
	var problems []error
	for _, entry := range entries {
		rest, temporary := strings.CutPrefix(entry.Name(), temporaryPrefix)
		if !temporary {
			continue
		}
		name := "runs/" + entry.Name()
		// Only Prune uses IDs for these names. Its files are of no use to anyone.
		if _, pruned := parseID(rest); !pruned {
			if info, err := root.Lstat(name); err != nil || time.Since(info.ModTime()) <= time.Hour {
				continue
			}
		}
		if err := removeAll(root, name); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// removeAll is like disk.RemoveAll, which also deletes what is in read-only directories, but never leaves root.
func removeAll(root *os.Root, name string) error {
	if root.RemoveAll(name) == nil {
		return nil
	}
	_ = fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = root.Chmod(path, 0o700)
		}
		return nil
	})
	if err := root.RemoveAll(name); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
