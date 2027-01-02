package forge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/reason"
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

// GitHub is a repo on GitHub, used as a GitHub App. It is safe for concurrent use, except that two calls of Fetch can't
// use the same directory at the same time.
type GitHub struct {
	config GitHubConfig
	client http.Client
	// signingIn holds a value while token is in use. Unlike a mutex, waiting for it can be cancelled.
	signingIn chan struct{}
	token     installationToken
}

// NewGitHub returns the configured repo. It doesn't connect to it yet.
func NewGitHub(config GitHubConfig) *GitHub {
	return &GitHub{config: config, client: http.Client{Timeout: 30 * time.Second}, signingIn: make(chan struct{}, 1)}
}

var commitHash = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ListPullRequests implements Forge.
func (g *GitHub) ListPullRequests(ctx context.Context) ([]PullRequest, error) {
	const perPage = 100
	var open []PullRequest
	for page := 1; ; page++ {
		type side struct {
			SHA  string
			Ref  string
			Repo *struct{ ID int64 }
		}
		var found []struct {
			Number     int
			Title      string
			Head, Base side
		}
		path := fmt.Sprintf("/repos/%s/pulls?state=open&per_page=%d&page=%d", g.config.Repo, perPage, page)
		if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
			return nil, err
		}
		for _, pr := range found {
			// The hash is passed to git, so it must not be anything else.
			if !commitHash.MatchString(pr.Head.SHA) {
				return nil, reason.New("GitHub sent an invalid commit")
			}
			// A fork that has been deleted has no repo.
			own := pr.Head.Repo != nil && pr.Base.Repo != nil && pr.Head.Repo.ID != 0 && pr.Head.Repo.ID == pr.Base.Repo.ID
			open = append(open, PullRequest{Number: pr.Number, Title: pr.Title, Head: pr.Head.SHA, Base: pr.Base.Ref, Fork: !own})
		}
		if len(found) < perPage {
			return open, nil
		}
	}
}

// BranchHead implements Forge.
func (g *GitHub) BranchHead(ctx context.Context, branch string) (string, error) {
	var found struct{ Object struct{ SHA string } }
	parts := strings.Split(branch, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	path := fmt.Sprintf("/repos/%s/git/ref/heads/%s", g.config.Repo, strings.Join(parts, "/"))
	if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
		return "", err
	}
	// The hash is passed to git, so it must not be anything else.
	if !commitHash.MatchString(found.Object.SHA) {
		return "", reason.New("GitHub sent an invalid commit")
	}
	return found.Object.SHA, nil
}

// headLimit is how long FetchHead may take.
const headLimit = 30 * time.Second

// FetchHead implements Forge.
func (g *GitHub) FetchHead(ctx context.Context, branch string) (commit string, err error) {
	// The server doesn't notice anything else meanwhile.
	limited, cancel := context.WithTimeout(ctx, headLimit)
	defer cancel()
	token, err := g.signIn(limited)
	if err != nil {
		return "", err
	}
	commit, err = git.RemoteHead(limited, g.config.GitURL, authorization(token), branch)
	switch {
	case err != nil:
		return "", unavailable(err)
	case !commitHash.MatchString(commit):
		return "", reason.New("GitHub doesn't have the branch")
	}
	return commit, nil
}

// Fetch implements Forge.
func (g *GitHub) Fetch(ctx context.Context, dir, branch, commit string) error {
	return g.fetch(ctx, func(header string) error { return git.Fetch(ctx, dir, g.config.GitURL, header, branch, commit) })
}

// FetchBranch implements Forge.
func (g *GitHub) FetchBranch(ctx context.Context, dir, branch string) error {
	return g.fetch(ctx, func(header string) error { return git.FetchBranch(ctx, dir, g.config.GitURL, header, branch) })
}

func (g *GitHub) fetch(ctx context.Context, fetch func(header string) error) error {
	token, err := g.signIn(ctx)
	if err != nil {
		return err
	}
	err = fetch(authorization(token))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, git.ErrRemote):
		return unavailable(err)
	case errors.Is(err, git.ErrMissing):
		return reason.Wrap("GitHub doesn't have the commit", err)
	case errors.Is(err, git.ErrSlow):
		return reason.Wrap("fetching the commit took too long", err)
	case errors.Is(err, git.ErrDamaged):
		return reason.Wrap("the clone was damaged and will be fetched again", err)
	default:
		return reason.Wrap("the clone can't be updated", err)
	}
}

func authorization(token string) (header string) {
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
}

func unavailable(err error) error {
	return reason.Wrap("GitHub is unavailable", fmt.Errorf("%w: %w", ErrUnavailable, err))
}

// SetCheck implements Forge.
func (g *GitHub) SetCheck(ctx context.Context, commit string, summary result.PublicSummary) (posted bool, err error) {
	type output struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	}
	name := "gruntled " + string(summary.Kind)
	externalID := summary.RunID
	if externalID == "" {
		externalID = fmt.Sprintf("pr%d-%s", summary.PR, summary.NotPlanned)
	}
	id, others, err := g.findCheck(ctx, commit, name, externalID, summary.Kind == result.KindApply)
	if err != nil || others && summary.NotPlanned == result.Fork {
		return false, err
	}
	method, path := http.MethodPost, "/repos/"+g.config.Repo+"/check-runs"
	if id != 0 {
		method, path = http.MethodPatch, fmt.Sprintf("%s/%d", path, id)
		// A check can't move to another commit.
		commit = ""
	}
	link := g.link(summary)
	err = g.call(ctx, method, path, struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha,omitempty"`
		ExternalID string `json:"external_id"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url,omitempty"`
		Output     output `json:"output"`
	}{
		name, commit, externalID, "completed", conclusion(summary), link,
		output{title(summary), text(summary, link)},
	}, nil)
	return err == nil, err
}

// link returns the URL of a run in the private UI, or nothing if there is no run.
func (g *GitHub) link(summary result.PublicSummary) string {
	if summary.RunID == "" {
		return ""
	}
	return strings.TrimRight(g.config.PublicURL, "/") + "/runs/" + summary.RunID
}

// UpsertComment implements Forge.
func (g *GitHub) UpsertComment(ctx context.Context, summary result.PublicSummary) (posted bool, err error) {
	id, err := g.findComment(ctx, summary.PR, commentMarker(summary))
	if err != nil {
		return false, err
	}
	method, path := http.MethodPatch, fmt.Sprintf("/repos/%s/issues/comments/%d", g.config.Repo, id)
	if id == 0 {
		if why := explain(summary); why != nil && why.quiet {
			return false, nil
		}
		method, path = http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", g.config.Repo, summary.PR)
	}
	err = g.call(ctx, method, path, map[string]string{"body": comment(summary, g.link(summary))}, nil)
	return err == nil, err
}

// UpsertDriftIssue implements Forge.
func (g *GitHub) UpsertDriftIssue(ctx context.Context, summary result.PublicSummary) error {
	found, err := g.findDriftIssues(ctx, "open")
	if err == nil && len(found) == 0 {
		found, err = g.findDriftIssues(ctx, "closed")
	}
	if err != nil {
		return err
	}
	method, path := http.MethodPost, fmt.Sprintf("/repos/%s/issues", g.config.Repo)
	content := map[string]string{"title": title(summary), "body": comment(summary, g.link(summary))}
	if len(found) > 0 {
		method, path = http.MethodPatch, fmt.Sprintf("%s/%d", path, found[0])
		content["state"] = "open"
	}
	return g.call(ctx, method, path, content, nil)
}

// CloseDriftIssue implements Forge.
func (g *GitHub) CloseDriftIssue(ctx context.Context) error {
	found, err := g.findDriftIssues(ctx, "open")
	if err != nil {
		return err
	}
	for _, number := range found {
		if err := g.call(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/%d", g.config.Repo, number), map[string]string{"state": "closed"}, nil); err != nil {
			return err
		}
	}
	return nil
}

// findDriftIssues returns the numbers of the issues about drift that this App opened and that have a state. There is more than one
// only if GitHub didn't list the first one soon enough. Anyone can write the same marker, and pull requests are listed as issues too.
func (g *GitHub) findDriftIssues(ctx context.Context, state string) (numbers []int, err error) {
	const perPage = 100
	for page := 1; ; page++ {
		var found []struct {
			Number      int
			Body        string
			App         *postedBy `json:"performed_via_github_app"`
			PullRequest *struct{} `json:"pull_request"`
		}
		path := fmt.Sprintf("/repos/%s/issues?state=%s&per_page=%d&page=%d", g.config.Repo, state, perPage, page)
		if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
			return nil, err
		}
		for _, issue := range found {
			if issue.PullRequest == nil && g.own(issue.App) && strings.HasPrefix(issue.Body, commentMarker(result.PublicSummary{Kind: result.KindDrift})) {
				numbers = append(numbers, issue.Number)
			}
		}
		if len(found) < perPage || len(numbers) > 0 && state == "closed" {
			return numbers, nil
		}
	}
}

// postedBy is the App that posted something. It is nil for a person.
type postedBy struct {
	ID       int64
	ClientID string `json:"client_id"`
}

// own reports whether this App posted something. The App can be configured with either of its IDs.
func (g *GitHub) own(app *postedBy) bool {
	return app != nil && (strconv.FormatInt(app.ID, 10) == g.config.AppID || app.ClientID == g.config.AppID)
}

// findComment returns the ID of this App's comment that starts with marker, or 0. Anyone can write the same marker.
func (g *GitHub) findComment(ctx context.Context, pr int, marker string) (int64, error) {
	const perPage = 100
	for page := 1; ; page++ {
		var found []struct {
			ID   int64
			Body string
			App  *postedBy `json:"performed_via_github_app"`
		}
		path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=%d&page=%d", g.config.Repo, pr, perPage, page)
		if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
			return 0, err
		}
		for _, comment := range found {
			if g.own(comment.App) && strings.HasPrefix(comment.Body, marker) {
				return comment.ID, nil
			}
		}
		if len(found) < perPage {
			return 0, nil
		}
	}
}

// RetryComments implements Forge.
func (g *GitHub) RetryComments(ctx context.Context, since time.Time) (retries []RetryComment, newest time.Time, err error) {
	const perPage = 100
	for page := 1; ; page++ {
		var found []struct {
			ID        int64
			Body      string
			IssueURL  string `json:"issue_url"`
			User      *struct{ Login string }
			CreatedAt time.Time `json:"created_at"`
			UpdatedAt time.Time `json:"updated_at"`
		}
		// One list for the whole repo takes one request, however many pull requests are open. In this order, a comment that is changed
		// meanwhile can't make another one disappear between two pages.
		path := fmt.Sprintf("/repos/%s/issues/comments?sort=created&direction=asc&since=%s&per_page=%d&page=%d",
			g.config.Repo, since.UTC().Format(time.RFC3339), perPage, page)
		if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
			return nil, time.Time{}, err
		}
		for _, comment := range found {
			if comment.UpdatedAt.After(newest) {
				newest = comment.UpdatedAt
			}
			first, _, _ := strings.Cut(strings.TrimSpace(comment.Body), "\n")
			number, err := strconv.Atoi(comment.IssueURL[strings.LastIndex(comment.IssueURL, "/")+1:])
			if strings.TrimSpace(first) != RetryCommand || err != nil {
				continue
			}
			retry := RetryComment{ID: comment.ID, PR: number, CreatedAt: comment.CreatedAt}
			if comment.User != nil {
				retry.User = comment.User.Login
			}
			retries = append(retries, retry)
		}
		if len(found) < perPage {
			return retries, newest, nil
		}
	}
}

// CanPush implements Forge. What a comment says about its author isn't enough, because GitHub hides private members of an organization
// from an App.
func (g *GitHub) CanPush(ctx context.Context, user string) (bool, error) {
	if user == "" {
		return false, nil
	}
	// GitHub calls maintain "write" here.
	var found struct{ Permission string }
	path := fmt.Sprintf("/repos/%s/collaborators/%s/permission", g.config.Repo, url.PathEscape(user))
	err := g.call(ctx, http.MethodGet, path, nil, &found)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return found.Permission == "admin" || found.Permission == "write", err
}

// findCheck returns the ID of the check that this App posted for a run or another answer, or 0. others reports whether the
// App posted any other check with this name on the commit, apart from those about forks. GitHub may have created it although no
// answer arrived, or the server may have stopped before it could record that.
//
// If single is true, every check of the App with this name counts as the one, whatever it was posted for.
func (g *GitHub) findCheck(ctx context.Context, commit, name, externalID string, single bool) (id int64, others bool, err error) {
	const perPage = 100
	for page := 1; ; page++ {
		var found struct {
			Checks []struct {
				ID         int64
				ExternalID string `json:"external_id"`
				App        *postedBy
			} `json:"check_runs"`
		}
		path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?check_name=%s&filter=all&per_page=%d&page=%d",
			g.config.Repo, commit, url.QueryEscape(name), perPage, page)
		if err := g.call(ctx, http.MethodGet, path, nil, &found); err != nil {
			return 0, false, err
		}
		for _, check := range found.Checks {
			switch {
			case !g.own(check.App):
			case single || check.ExternalID == externalID:
				id = check.ID
			case !strings.HasSuffix(check.ExternalID, "-"+string(result.Fork)):
				others = true
			}
		}
		if len(found.Checks) < perPage {
			return id, others, nil
		}
	}
}

// call sends a request as the App's installation and reads the response into out, unless it is nil.
func (g *GitHub) call(ctx context.Context, method, path string, body, out any) error {
	token, err := g.signIn(ctx)
	if err != nil {
		return err
	}
	err = g.send(ctx, method, path, token, body, out)
	if errors.Is(err, errUnauthorized) {
		g.signOut(ctx, token)
	}
	return err
}

// errUnauthorized means that GitHub doesn't accept the token of a request.
var errUnauthorized = errors.New("unauthorized")

// errNotFound means that GitHub doesn't have what a request is about.
var errNotFound = errors.New("not found")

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
		return unavailable(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= 300 {
		var problem struct{ Message string }
		_ = json.NewDecoder(io.LimitReader(response.Body, 1<<16)).Decode(&problem)
		err := fmt.Errorf("%s %s: %s %s", method, request.URL.Path, response.Status, problem.Message)
		if response.StatusCode >= 500 || rateLimited(response) {
			return unavailable(err)
		}
		switch response.StatusCode {
		case http.StatusUnauthorized:
			err = fmt.Errorf("%w: %w", errUnauthorized, err)
		case http.StatusNotFound:
			err = fmt.Errorf("%w: %w", errNotFound, err)
		}
		return reason.Wrap(fmt.Sprintf("GitHub refused a request with status %d", response.StatusCode), err)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return unavailable(fmt.Errorf("%s %s: %w", method, request.URL.Path, err))
	}
	return nil
}

// rateLimited reports whether GitHub refused a request only because there were too many.
func rateLimited(response *http.Response) bool {
	return response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusForbidden &&
		(response.Header.Get("Retry-After") != "" || response.Header.Get("X-RateLimit-Remaining") == "0")
}
