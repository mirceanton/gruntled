// Package server watches a repo on GitHub and plans its pull requests.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
)

const (
	// mainBranch is what pull requests are merged into before they are planned.
	mainBranch = "main"
	// maxWait is the longest wait between polls while they fail.
	maxWait = 15 * time.Minute
)

type server struct {
	config config
	forge  forge.Forge
	log    *slog.Logger
}

// Run plans pull requests until ctx is cancelled. Its configuration comes from the environment. What it writes to log
// can be public, so that never includes anything Terragrunt printed.
func Run(ctx context.Context, log io.Writer) error {
	config, err := configFromEnv()
	if err != nil {
		return err
	}
	s := &server{config, forge.NewGitHub(config.github), slog.New(slog.NewTextHandler(log, nil))}
	s.log.Info("watching pull requests", "repo", config.github.Repo, "interval", config.pollInterval)
	for wait := config.pollInterval; ; {
		if s.poll(ctx) {
			wait = config.pollInterval
		} else {
			wait = min(2*wait, max(maxWait, config.pollInterval))
		}
		select {
		case <-ctx.Done():
			s.log.Info("stopped")
			return nil
		case <-time.After(wait):
		}
	}
}

// poll brings every open pull request up to date. It reports whether everything worked, and what didn't is tried again
// by the next poll.
func (s *server) poll(ctx context.Context) bool {
	open, err := s.forge.ListPullRequests(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("could not list pull requests", "error", err)
		}
		return false
	}
	ok := true
	for _, pr := range open {
		// A fork's code must never run here, because it would run with the secrets.
		if pr.Fork {
			continue
		}
		if err := s.update(ctx, store.PullRequest{Number: pr.Number, Head: pr.Head}); err != nil {
			if ctx.Err() != nil {
				return false
			}
			s.log.Error("could not update the pull request", "pr", pr.Number, "commit", pr.Head, "error", err)
			ok = false
		}
	}
	return ok
}

// update plans a pull request's commit and posts the result, unless that was done before. Results are read back from
// disk, so one that couldn't be posted is posted later, even after a restart.
func (s *server) update(ctx context.Context, pr store.PullRequest) error {
	saved, err := store.FindPlan(s.config.run.Results, pr)
	if err != nil {
		return err
	}
	if saved == nil {
		s.log.Info("planning", "pr", pr.Number, "commit", pr.Head)
		planErr := s.plan(ctx, pr)
		if saved, err = store.FindPlan(s.config.run.Results, pr); err != nil || saved == nil {
			return errors.Join(planErr, err)
		}
		if planErr != nil {
			// The run was saved as failed, so there is a result to post.
			s.log.Error("the plan failed", "run", saved.ID, "error", planErr)
		}
	}
	if saved.Posted() {
		return nil
	}
	summary, err := saved.Summary()
	if err != nil {
		return err
	}
	if err := s.forge.SetCheck(ctx, pr.Head, summary); err != nil {
		return fmt.Errorf("the result of run %s is kept and will be posted later: %w", saved.ID, err)
	}
	s.log.Info("posted the check", "pr", pr.Number, "run", saved.ID, "result", summary.Result, "risk", summary.Risk)
	return saved.MarkPosted(time.Now())
}

// plan plans a pull request as it would be after merging it. If it returns an error without saving a run that failed,
// nothing is known about the pull request yet.
func (s *server) plan(ctx context.Context, pr store.PullRequest) error {
	config := s.config.run
	config.PullRequest = &pr
	repo := filepath.Join(s.config.workDir, "repo.git")
	if err := s.forge.Fetch(ctx, repo, mainBranch, pr.Head); err != nil {
		return err
	}
	err := git.CheckOutMerged(ctx, repo, config.Repo, mainBranch, pr.Head)
	var conflict *git.ConflictError
	if errors.As(err, &conflict) {
		return errors.Join(err, run.Fail(ctx, config, conflict.Details))
	}
	if err != nil {
		return err
	}
	if config.Env, err = s.config.terragruntEnv(); err != nil {
		return err
	}
	_, err = run.Plan(ctx, config)
	return err
}

// trimNewline removes the line end that most editors and tools add to a file.
func trimNewline(value []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(value), "\n"), "\r")
}
