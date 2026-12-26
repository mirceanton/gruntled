package forge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/result"
)

// GitHubConfig says which repo to use and how to sign in.
type GitHubConfig struct {
	// Repo is owner/name.
	Repo string
	// APIURL is the API's base URL, and GitURL is the repo's git remote.
	APIURL, GitURL string
	// AppID identifies the GitHub App, and KeyFile holds its private key. The file is read again before each use.
	AppID, KeyFile string
	// PublicURL is the base URL of the private UI, for links.
	PublicURL string
}

// GitHub is a repo on GitHub, used as a GitHub App. It isn't safe for concurrent use.
type GitHub struct {
	config GitHubConfig
	client http.Client
	token  installationToken
}

// NewGitHub returns the configured repo. It doesn't connect to it yet.
func NewGitHub(config GitHubConfig) *GitHub {
	return &GitHub{config: config, client: http.Client{Timeout: 30 * time.Second}}
}

var commitHash = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ListPullRequests implements Forge.
func (g *GitHub) ListPullRequests(ctx context.Context) ([]PullRequest, error) {
	const perPage = 100
	var open []PullRequest
	for page := 1; ; page++ {
		type side struct {
			SHA  string
			Repo *struct{ ID int64 }
		}
		var found []struct {
			Number     int
			Head, Base side
		}
		path := fmt.Sprintf("/repos/%s/pulls?state=open&per_page=%d&page=%d", g.config.Repo, perPage, page)
		if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
			return nil, err
		}
		for _, pr := range found {
			// The hash is passed to git, so it must not be anything else.
			if !commitHash.MatchString(pr.Head.SHA) {
				return nil, fmt.Errorf("GitHub sent an invalid commit for pull request %d", pr.Number)
			}
			// A fork that has been deleted has no repo.
			own := pr.Head.Repo != nil && pr.Base.Repo != nil && pr.Head.Repo.ID != 0 && pr.Head.Repo.ID == pr.Base.Repo.ID
			open = append(open, PullRequest{Number: pr.Number, Head: pr.Head.SHA, Fork: !own})
		}
		if len(found) < perPage {
			return open, nil
		}
	}
}

// Fetch implements Forge.
func (g *GitHub) Fetch(ctx context.Context, dir, branch, commit string) error {
	token, err := g.signIn(ctx)
	if err != nil {
		return err
	}
	credentials := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return git.Fetch(ctx, dir, g.config.GitURL, "Authorization: Basic "+credentials, branch, commit)
}

// SetCheck implements Forge.
func (g *GitHub) SetCheck(ctx context.Context, commit string, summary result.PublicSummary) error {
	type output struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	}
	link := strings.TrimRight(g.config.PublicURL, "/") + "/runs/" + summary.RunID
	return g.call(ctx, http.MethodPost, "/repos/"+g.config.Repo+"/check-runs", struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url"`
		Output     output `json:"output"`
	}{
		"gruntled " + string(summary.Kind), commit, "completed", conclusion(summary), link,
		output{title(summary), text(summary, link)},
	}, nil)
}

// call sends a request as the App's installation and reads the response into out, unless it is nil.
func (g *GitHub) call(ctx context.Context, method, path string, body, out any) error {
	token, err := g.signIn(ctx)
	if err != nil {
		return err
	}
	return g.send(ctx, method, path, token, body, out)
}

func (g *GitHub) send(ctx context.Context, method, path, token string, body, out any) error {
	var content io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.config.APIURL, "/")+path, content)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("User-Agent", "gruntled")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := g.client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= 300 {
		if response.StatusCode == http.StatusUnauthorized {
			g.token = installationToken{}
		}
		var problem struct{ Message string }
		_ = json.NewDecoder(io.LimitReader(response.Body, 1<<16)).Decode(&problem)
		return fmt.Errorf("%s %s: %s %s", method, request.URL.Path, response.Status, problem.Message)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: %w", method, request.URL.Path, err)
	}
	return nil
}
