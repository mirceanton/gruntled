package forge_test

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/mirceanton/gruntled/internal/forge"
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
}
