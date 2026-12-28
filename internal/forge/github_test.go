package forge_test

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/test/github"
)

// The server polls while it plans, so both can find that they need a token.
func TestConcurrentUseSignsInOnce(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	key := filepath.Join(t.TempDir(), "key.pem")
	hub.NewKey(t, key)
	commit := hub.Push(t)
	g := forge.NewGitHub(forge.GitHubConfig{
		Repo: github.Repo, APIURL: hub.URL, GitURL: hub.GitURL, AppID: github.AppID, KeyFile: key,
	})
	clone := filepath.Join(t.TempDir(), "repo.git")
	var wait sync.WaitGroup
	wait.Go(func() {
		if err := g.Fetch(t.Context(), clone, "main", commit); err != nil {
			t.Error(err)
		}
	})
	for range 10 {
		wait.Go(func() {
			if _, err := g.ListPullRequests(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	if tokens := hub.Tokens(); tokens != 1 {
		t.Errorf("signed in %d times, want once", tokens)
	}

	hub.RevokeToken()
	if _, err := g.ListPullRequests(t.Context()); err == nil {
		t.Error("the fake accepted a token that was revoked")
	}
	if _, err := g.ListPullRequests(t.Context()); err != nil {
		t.Errorf("a refused token was used again: %v", err)
	}
}

func driftOf(outcome result.Completion, id string) result.PublicSummary {
	unit := result.PublicUnit{Name: "app", Status: result.Changes, Counts: &result.Counts{Update: 2}}
	return result.PublicSummary{Kind: result.KindDrift, RunID: id, Commit: "c15c54e", Result: outcome, Risk: result.Medium,
		Units: []result.PublicUnit{unit, {Name: "dns", Status: result.NoChanges, Counts: &result.Counts{}}}}
}

func TestDriftIssueIsReused(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	key := filepath.Join(t.TempDir(), "key.pem")
	hub.NewKey(t, key)
	g := forge.NewGitHub(forge.GitHubConfig{
		Repo: github.Repo, APIURL: hub.URL, GitURL: hub.GitURL, AppID: github.AppID, KeyFile: key, PublicURL: "https://gruntled.example.invalid",
	})
	upsert := func(outcome result.Completion, id string) error {
		return g.UpsertDriftIssue(t.Context(), driftOf(outcome, id))
	}
	if err := upsert(result.Drifted, "1"); err == nil {
		t.Error("the fake accepts issues without the permission")
	}
	hub.AllowIssues()
	// There is nothing to close, and a clean check opens nothing.
	if err := g.CloseDriftIssue(t.Context()); err != nil || len(hub.Issues()) != 0 {
		t.Fatalf("got %v and issues %+v", err, hub.Issues())
	}
	// GitHub opens the issue, but its answer is lost.
	hub.LoseNextAnswer()
	if err := upsert(result.Drifted, "1"); err == nil {
		t.Fatal("the lost answer wasn't noticed")
	}
	if err := upsert(result.Drifted, "2"); err != nil {
		t.Fatal(err)
	}
	// Nobody else's issue may be changed, whatever it says. There is more than one page, with pull requests in it.
	for i := range 120 {
		hub.AddIssue(i%2, "Drift in 1 unit", hub.OwnIssues()[0].Body)
		hub.SetPullRequest(i+1, strings.Repeat("a", 40))
	}
	own := func(state string, parts ...string) {
		t.Helper()
		issues := hub.OwnIssues()
		if len(issues) != 1 || issues[0].State != state {
			t.Fatalf("got issues %+v, want one that is %s", issues, state)
		}
		for _, part := range parts {
			if !strings.Contains(issues[0].Title+"\n"+issues[0].Body, part) {
				t.Errorf("%q is missing from %+v", part, issues[0])
			}
		}
	}
	own("open", "Drift in 1 unit\n", "| `app` | changes | 0 | 2 | 0 | 0 |", "1 unit has no changes.", "https://gruntled.example.invalid/runs/2\n", "`c15c54e`")
	if err := g.CloseDriftIssue(t.Context()); err != nil {
		t.Fatal(err)
	}
	own("closed")
	if err := upsert(result.Incomplete, "3"); err != nil {
		t.Fatal(err)
	}
	own("open", "Not every unit could be checked for drift\n", "/runs/3\n")
	for _, issue := range hub.Issues() {
		if (issue.App == nil || issue.App.ID == 1) && (issue.State != "open" || strings.Contains(issue.Body, "/runs/3")) {
			t.Fatalf("someone else's issue was changed: %+v", issue)
		}
	}
}

func TestBranchHead(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	key := filepath.Join(t.TempDir(), "key.pem")
	hub.NewKey(t, key)
	hub.Push(t)
	hub.Checkout(t, "release/v1")
	commit := hub.Push(t)
	g := forge.NewGitHub(forge.GitHubConfig{
		Repo: github.Repo, APIURL: hub.URL, GitURL: hub.GitURL, AppID: github.AppID, KeyFile: key,
	})
	if got, err := g.BranchHead(t.Context(), "release/v1"); err != nil || got != commit {
		t.Errorf("got %s, %v, want %s", got, err, commit)
	}
	if got, err := g.BranchHead(t.Context(), "missing"); err == nil || got != "" {
		t.Errorf("got %q, %v for a branch that doesn't exist", got, err)
	}
	// Git finds this name too when it looks for the other one.
	hub.Checkout(t, "a/refs/heads/release/v1")
	hub.Push(t)
	hub.AnswerBranch(strings.Repeat("a", 40))
	if got, err := g.FetchHead(t.Context(), "release/v1"); err != nil || got != commit {
		t.Errorf("got %s, %v from git, want %s", got, err, commit)
	}
	if got, err := g.FetchHead(t.Context(), "missing"); err == nil || got != "" || errors.Is(err, forge.ErrUnavailable) {
		t.Errorf("got %q, %v from git for a branch that doesn't exist", got, err)
	}
	hub.SetDown(true)
	if got, err := g.FetchHead(t.Context(), "release/v1"); !errors.Is(err, forge.ErrUnavailable) || got != "" {
		t.Errorf("got %q, %v from git during an outage", got, err)
	}
}
