package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
)

// Retention says how long runs are kept after they ended.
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
	// there more than once, and so can one whose comment still shows an older commit.
	Commits []PullRequest
}

// Problem is something that kept Prune from deleting everything.
type Problem struct {
	// Key is the same as long as the problem is the same. It is private.
	Key string
	Err error
}

// problems collects what goes wrong. What has the same reason becomes one problem, unless it has a key of its own, because
// there can be thousands of runs.
type problems struct {
	list []Problem
	seen map[string]bool
}

func (p *problems) add(why string, err error) { p.addKey(why, why, err) }

func (p *problems) addKey(key, why string, err error) {
	if p.seen == nil {
		p.seen = make(map[string]bool)
	}
	if !p.seen[key] {
		p.seen[key] = true
		p.list = append(p.list, Problem{key, reason.Wrap(why, err)})
	}
}

const (
	cannotRead   = "GRUNTLED_RESULTS_DIR can't be read"
	cannotDelete = "some files in GRUNTLED_RESULTS_DIR can't be deleted"
)

// Prune deletes the runs whose period is over, and returns how many. Readers find a run whole or not at all.
//
// These are always kept:
//   - the one that this server is running
//   - the last run of each kind with each outcome. So everything stays that the UI and the metrics say about last runs.
//   - any run whose files may be needed to recover a state, see Run.MarkUnsaved
//   - any apply that never said how it ended. The CLI may be running it, and nothing tells that apart from a killed one.
//   - any run that can't be read now or is from another version of gruntled, because it may be one of those
//   - for each open pull request, its last run and the plan of its newest commit, without which the commit would be planned
//     again. That is also the only plan that can still have to be posted. The same goes for the commit that its comment shows,
//     because the comment links to that plan.
//   - every run of a pull request, if nobody knows which ones are open
//
// It needs no free space, and never deletes anything behind a link. After a problem, it still deletes what it can, and it
// returns the problem each time. complete is false if it couldn't check everything, so that there may be more problems than it
// found. If ctx is cancelled, it stops soon.
func (h *History) Prune(ctx context.Context, keep Retention, open OpenPullRequests) (deleted int, found []Problem, complete bool) {
	var problems problems
	if keep.Applies <= 0 || keep.Others <= 0 {
		problems.add("the periods for keeping runs aren't set", errors.New("a period is missing"))
		return 0, problems.list, false
	}
	root, err := os.OpenRoot(h.root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil, true
	}
	if err != nil {
		problems.add(cannotRead, err)
		return 0, problems.list, false
	}
	defer func() { _ = root.Close() }()
	// This fails if it is a link out of the results directory.
	if _, err := root.Stat("runs"); errors.Is(err, fs.ErrNotExist) {
		return 0, nil, true
	} else if err != nil {
		problems.add("runs in GRUNTLED_RESULTS_DIR can't be used, or links to another place", err)
		return 0, problems.list, false
	}
	if err := deleteLeftovers(root); err != nil {
		problems.add(cannotDelete, err)
	}
	runs, err := h.open()
	if err != nil {
		problems.add(cannotRead, err)
		return 0, problems.list, false
	}
	expired, complete := h.expired(ctx, runs, keep, open, &problems)
	for _, id := range expired {
		if ctx.Err() != nil {
			break
		}
		// A new directory would need space, so this can't do the same as Discard.
		temporary := "runs/" + temporaryPrefix + id
		err := root.Rename("runs/"+id, temporary)
		if err == nil {
			err = disk.RemoveAllIn(root, temporary)
		}
		if err != nil {
			problems.add(cannotDelete, fmt.Errorf("%s: %w", id, err))
			continue
		}
		deleted++
	}
	return deleted, problems.list, complete && ctx.Err() == nil
}

// expired returns the IDs of the runs that can be deleted, or none if ctx is cancelled. complete is false if it couldn't check
// every run.
func (h *History) expired(ctx context.Context, runs *Runs, keep Retention, open OpenPullRequests, problems *problems) (expired []string, complete bool) {
	type group struct {
		kind    result.Kind
		outcome Outcome
	}
	// Runs of pull requests can't be deleted while nobody knows which ones are open, so nothing says whether that would work.
	complete = open.Known
	wanted, own := make(map[string]bool), make(map[string]bool)
	last := make(map[group]Digest)
	digests := make(map[string]Digest)
	ofPR := make(map[int][]string)
	for _, id := range runs.ids {
		if ctx.Err() != nil {
			return nil, false
		}
		if id.pr != 0 {
			ofPR[id.pr] = append(ofPR[id.pr], id.name)
		}
		// This comes before reading, because the run may end meanwhile.
		own[id.name] = h.isRunning(id.name)
		digest, err := h.digest(runs, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			problems.add("a saved run can't be read, so it isn't deleted", fmt.Errorf("%s: %w", id.name, err))
			complete = false
			continue
		}
		digests[id.name] = digest
		if digest.Outcome == IsRunning || own[id.name] || digest.unsaved {
			wanted[id.name] = true
		}
		// The UI goes by the ID, and the metrics by the age. Both are the same unless the clock was set back.
		g := group{id.kind, digest.Outcome}
		if before, found := last[g]; !found {
			wanted[id.name], last[g] = true, digest
		} else if digest.At.After(before.At) {
			last[g] = digest
		}
	}
	for _, digest := range last {
		wanted[digest.ID] = true
	}
	for _, pr := range open.Commits {
		names := ofPR[pr.Number]
		if ctx.Err() != nil {
			return nil, false
		}
		if len(names) == 0 {
			continue
		}
		wanted[names[0]] = true
		plan, err := runs.findPlan(pr)
		switch {
		case err != nil:
			problems.addKey(fmt.Sprintf("pull request %d: %v", pr.Number, err),
				"a saved plan can't be used, so no run of its pull request is deleted", err)
			for _, name := range names {
				wanted[name] = true
			}
		case plan != nil:
			wanted[plan.ID] = true
		}
	}
	for _, id := range runs.ids {
		digest, known := digests[id.name]
		if !known || own[id.name] || h.clock.Age(digest.At) <= keep.of(id.kind) {
			continue
		}
		// These are problems whether or not something else keeps the run as well.
		switch {
		case digest.undecided != "":
			problems.add("saved runs can't be read or are from another version of gruntled, so they aren't deleted",
				fmt.Errorf("%s: %s", id.name, digest.undecided))
		case digest.unended && id.kind == result.KindApply:
			problems.add("saved applies never said how they ended, so they aren't deleted", errors.New(id.name))
		case !wanted[id.name] && (id.pr == 0 || open.Known):
			expired = append(expired, id.name)
		}
	}
	return expired, complete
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
		if err := disk.RemoveAllIn(root, name); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(problems...)
}
