// Package github is a fake GitHub for tests: the parts of its API that gruntled uses, and a git remote. It accepts only
// what a GitHub App with a valid key could send, and records every request it gets.
package github

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// Repo is the only repo.
	Repo = "example/infrastructure"
	// AppID identifies the only GitHub App. It is installed on Repo.
	AppID = "12345"

	installation = 678
	// firstIssue keeps the numbers of issues apart from those of pull requests.
	firstIssue = 5000
)

// Check is a check run that was posted.
type Check struct {
	ID         int    `json:"id"`
	ExternalID string `json:"external_id"`
	App        app    `json:"app"`
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

type app struct {
	ID int `json:"id"`
}

// Comment is a comment on a pull request.
type Comment struct {
	ID   int    `json:"id"`
	Body string `json:"body"`
	// App is nil if a person wrote it.
	App       *app      `json:"performed_via_github_app"`
	User      *user     `json:"user"`
	IssueURL  string    `json:"issue_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	pr        int
}

type user struct {
	Login string `json:"login"`
}

// newComment needs s.mu to be held.
func (s *Server) newComment(pr int, login, body string, app *app) Comment {
	now := time.Now().UTC().Truncate(time.Second)
	return Comment{ID: len(s.comments) + 1, Body: body, App: app, User: &user{login}, pr: pr, CreatedAt: now, UpdatedAt: now,
		IssueURL: fmt.Sprintf("%s/repos/%s/issues/%d", s.URL, Repo, pr)}
}

// Issue is an issue, never a pull request.
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	// App is nil if a person opened it.
	App *app `json:"performed_via_github_app"`
}

// Server is a running fake.
type Server struct {
	// URL is the API, and GitURL is Repo's git remote.
	URL, GitURL string
	// Work is a clone of Repo. Edit it, then call Push.
	Work string

	mu        sync.Mutex
	key       *rsa.PublicKey
	tokens    int
	token     string
	down      bool
	stalled   bool
	loseNext  bool
	onCheck   func(*http.Request) int
	onComment func(*http.Request) int
	onBranch  func(*http.Request) int
	// onPermission is for requests about what a user may do.
	onPermission func(*http.Request) int
	outdated     string
	onIssue      func(*http.Request) int
	issues       []Issue
	// mayUseIssues means that the App has the Issues permission.
	mayUseIssues bool
	packs        int
	refused      []string
	pulls        []pull
	checks       []Check
	comments     []Comment
	// permissions holds those of every collaborator.
	permissions map[string]string
	received    bytes.Buffer
}

type pull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Head   ref    `json:"head"`
	Base   ref    `json:"base"`
}

type ref struct {
	Ref  string `json:"ref,omitempty"`
	SHA  string `json:"sha,omitempty"`
	Repo *repo  `json:"repo"`
}

type repo struct {
	ID       int    `json:"id"`
	FullName string `json:"full_name"`
}

// Start starts a fake that listens on address until the test ends.
func Start(t testing.TB, address string) *Server {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	url := "http://" + listener.Addr().String()
	s := &Server{URL: url, GitURL: url + "/git/" + Repo + ".git", Work: filepath.Join(dir, "work")}

	bare := filepath.Join(dir, "git", Repo+".git")
	command(t, dir, "git", "init", "--quiet", "--bare", "--initial-branch=main", bare)
	command(t, dir, "git", "init", "--quiet", "--initial-branch=main", s.Work)
	s.git(t, "remote", "add", "origin", bare)
	// Maintenance would go on in the background after a commit or a push, and change files that tests copy or delete.
	for _, repo := range []string{bare, s.Work} {
		command(t, repo, "git", "config", "maintenance.auto", "false")
	}

	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(command(t, dir, "git", "--exec-path")), "git-http-backend"),
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Join(dir, "git"), "GIT_HTTP_EXPORT_ALL=1"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/"+Repo+"/installation", s.asApp(s.getInstallation))
	mux.HandleFunc(fmt.Sprintf("POST /app/installations/%d/access_tokens", installation), s.asApp(s.createToken))
	mux.HandleFunc("GET /repos/"+Repo+"/pulls", s.asInstallation(s.listPulls))
	mux.HandleFunc("GET /repos/"+Repo+"/git/ref/heads/{branch...}", s.asInstallation(s.hooked(&s.onBranch, s.getBranch(bare))))
	mux.HandleFunc("POST /repos/"+Repo+"/check-runs", s.asInstallation(s.hooked(&s.onCheck, s.createCheck)))
	mux.HandleFunc("PATCH /repos/"+Repo+"/check-runs/{id}", s.asInstallation(s.hooked(&s.onCheck, s.updateCheck)))
	mux.HandleFunc("GET /repos/"+Repo+"/commits/{commit}/check-runs", s.asInstallation(s.hooked(&s.onCheck, s.listChecks)))
	mux.HandleFunc("GET /repos/"+Repo+"/issues/{pr}/comments", s.asInstallation(s.hooked(&s.onComment, s.listComments)))
	mux.HandleFunc("POST /repos/"+Repo+"/issues/{pr}/comments", s.asInstallation(s.hooked(&s.onComment, s.createComment)))
	mux.HandleFunc("PATCH /repos/"+Repo+"/issues/comments/{id}", s.asInstallation(s.hooked(&s.onComment, s.updateComment)))
	mux.HandleFunc("GET /repos/"+Repo+"/issues/comments", s.asInstallation(s.listAllComments))
	mux.HandleFunc("GET /repos/"+Repo+"/collaborators/{user}/permission", s.asInstallation(s.hooked(&s.onPermission, s.getPermission)))
	mux.HandleFunc("GET /repos/"+Repo+"/issues", s.asInstallation(s.hooked(&s.onIssue, s.withIssues(s.listIssues))))
	mux.HandleFunc("POST /repos/"+Repo+"/issues", s.asInstallation(s.hooked(&s.onIssue, s.withIssues(s.createIssue))))
	mux.HandleFunc("PATCH /repos/"+Repo+"/issues/{number}", s.asInstallation(s.hooked(&s.onIssue, s.withIssues(s.updateIssue))))
	mux.Handle("/git/", s.withGitCredentials(backend))
	server := &http.Server{Handler: s.record(mux), ReadHeaderTimeout: time.Minute}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return s
}

// NewKey writes a new private key for the App to file. Older keys and everything signed with them stop working.
func (s *Server) NewKey(t testing.TB, file string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.key, s.token = &key.PublicKey, ""
}

// RevokeToken makes the current installation token stop working.
func (s *Server) RevokeToken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = ""
}

// Tokens returns how many installation tokens were created.
func (s *Server) Tokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokens
}

// SetDown makes every request fail, or work again.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// RemoteText is in the answers of a git remote that refuses to send packs.
const RemoteText = "text-from-the-remote"

// RefusePacks makes the git remote answer only requests for commits with an HTTP status, or send them again if it is 0.
// With commits, it refuses only requests that name one of them.
func (s *Server) RefusePacks(status int, commits ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.packs, s.refused = status, commits
}

// StallGit makes the git remote accept requests without ever answering them, or answer again.
func (s *Server) StallGit(stalled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stalled = stalled
}

// LoseNextAnswer makes the connection break after the next check or comment has been created, or a comment has been changed, but before the answer.
func (s *Server) LoseNextAnswer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseNext = true
}

// OnCheck sets a function that runs before each request about checks. If it returns anything but 0, the request fails with
// that HTTP status. nil removes it.
func (s *Server) OnCheck(hook func(*http.Request) (status int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onCheck = hook
}

// OnComment is OnCheck for requests about comments.
func (s *Server) OnComment(hook func(*http.Request) (status int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onComment = hook
}

// OnPermission is OnCheck for requests about what a user may do.
func (s *Server) OnPermission(hook func(*http.Request) (status int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onPermission = hook
}

// OnBranch is OnCheck for requests about the newest commit of a branch.
func (s *Server) OnBranch(hook func(*http.Request) (status int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onBranch = hook
}

// AnswerBranch makes the API say that this is the newest commit of every branch, or tell the truth again if it is empty. The real one can
// be outdated for a while. Git isn't.
func (s *Server) AnswerBranch(commit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outdated = commit
}

// OnIssue is OnCheck for requests about issues.
func (s *Server) OnIssue(hook func(*http.Request) (status int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onIssue = hook
}

// AllowIssues gives the App the Issues permission, which it doesn't have at first.
func (s *Server) AllowIssues() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mayUseIssues = true
}

// AddIssue adds an open issue of another App, or of a person if appID is 0, and returns its number.
func (s *Server) AddIssue(appID int, title, body string) (number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	issue := Issue{Number: firstIssue + len(s.issues), Title: title, Body: body, State: "open"}
	if appID != 0 {
		issue.App = &app{appID}
	}
	s.issues = append(s.issues, issue)
	return issue.Number
}

// SetIssueState closes or opens an issue, like a person can.
func (s *Server) SetIssueState(number int, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[number-firstIssue].State = state
}

// Issues returns all issues, whoever opened them.
func (s *Server) Issues() []Issue {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.issues)
}

// OwnIssues returns the issues that the App opened.
func (s *Server) OwnIssues() []Issue {
	return slices.DeleteFunc(s.Issues(), func(issue Issue) bool { return issue.App == nil || strconv.Itoa(issue.App.ID) != AppID })
}

func (s *Server) hooked(on *func(*http.Request) int, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		hook := *on
		s.mu.Unlock()
		if hook != nil {
			if status := hook(r); status != 0 {
				reply(w, status, map[string]string{"message": "refused by the test"})
				return
			}
		}
		next(w, r)
	}
}

// AddCheck adds a check that another App posted.
func (s *Server) AddCheck(check Check) {
	s.mu.Lock()
	defer s.mu.Unlock()
	check.ID = len(s.checks) + 1
	s.checks = append(s.checks, check)
}

// AddComment adds a comment that another App posted, or a person if app is 0.
func (s *Server) AddComment(pr, appID int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	comment := s.newComment(pr, "somebody", body, nil)
	if appID != 0 {
		comment.App = &app{appID}
	}
	s.comments = append(s.comments, comment)
}

// CommentAs adds a comment of a person. permission is what GitHub says about what they may do in Repo, or empty if it doesn't know them.
func (s *Server) CommentAs(login, permission string, pr int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permissions == nil {
		s.permissions = make(map[string]string)
	}
	s.permissions[login] = permission
	s.comments = append(s.comments, s.newComment(pr, login, body, nil))
}

// PushFile commits an empty file and pushes it, even if no file system can hold a file with that name.
func (s *Server) PushFile(t testing.TB, name string) string {
	t.Helper()
	s.git(t, "add", ".")
	empty := strings.TrimSpace(s.git(t, "hash-object", "-w", os.DevNull))
	s.git(t, "update-index", "--add", "--cacheinfo", "100644,"+empty+","+name)
	s.git(t, "commit", "--quiet", "--message", "test")
	s.git(t, "push", "--quiet", "--force", "origin", "HEAD")
	return strings.TrimSpace(s.git(t, "rev-parse", "HEAD"))
}

// PushLinks commits symbolic links that all have the same target, and pushes them, even if no file system can hold them.
func (s *Server) PushLinks(t testing.TB, target []byte, names ...string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(file, target, 0o600); err != nil {
		t.Fatal(err)
	}
	s.git(t, "add", ".")
	hash := strings.TrimSpace(s.git(t, "hash-object", "-w", "--no-filters", file))
	args := []string{"update-index", "--add"}
	for _, name := range names {
		args = append(args, "--cacheinfo", "120000,"+hash+","+name)
	}
	s.git(t, args...)
	s.git(t, "commit", "--quiet", "--message", "test")
	s.git(t, "push", "--quiet", "--force", "origin", "HEAD")
	return strings.TrimSpace(s.git(t, "rev-parse", "HEAD"))
}

// Checkout switches Work to a branch. A new branch starts at main.
func (s *Server) Checkout(t testing.TB, branch string) {
	t.Helper()
	if exec.Command("git", "-C", s.Work, "checkout", "--quiet", branch).Run() != nil {
		s.git(t, "checkout", "--quiet", "-b", branch, "main")
	}
}

// Push commits everything in Work, pushes its branch and returns the new commit.
func (s *Server) Push(t testing.TB) string {
	t.Helper()
	s.git(t, "add", ".")
	// The random message gives commits without changes different hashes, even within a second.
	s.git(t, "commit", "--quiet", "--allow-empty", "--message", rand.Text())
	s.git(t, "push", "--quiet", "--force", "origin", "HEAD")
	return strings.TrimSpace(s.git(t, "rev-parse", "HEAD"))
}

// Reset makes the branch that is checked out go back to a commit.
func (s *Server) Reset(t testing.TB, sha string) {
	t.Helper()
	s.git(t, "reset", "--quiet", "--hard", sha)
	s.git(t, "push", "--quiet", "--force", "origin", "HEAD")
}

// Title returns the title of every pull request with this number. Anyone who can open one chooses its title.
func Title(number int) string { return fmt.Sprintf("Change %d <script>alert(1)</script>", number) }

// SetPullRequest opens a pull request, or gives an open one a new commit.
func (s *Server) SetPullRequest(number int, sha string) {
	s.setPull(number, sha, "main", &repo{1, Repo})
}

// SetPullRequestInto is SetPullRequest for one that targets another branch.
func (s *Server) SetPullRequestInto(branch string, number int, sha string) {
	s.setPull(number, sha, branch, &repo{1, Repo})
}

// SetForkPullRequest opens a pull request from a fork, or from one that has been deleted.
func (s *Server) SetForkPullRequest(number int, sha string, deleted bool) {
	if deleted {
		s.setPull(number, sha, "main", nil)
	} else {
		s.setPull(number, sha, "main", &repo{2, "someone/infrastructure"})
	}
}

func (s *Server) setPull(number int, sha, into string, from *repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	opened := pull{Number: number, Title: Title(number), State: "open", Head: ref{SHA: sha, Repo: from}, Base: ref{Ref: into, Repo: &repo{1, Repo}}}
	for i, pull := range s.pulls {
		if pull.Number == number {
			s.pulls[i] = opened
			return
		}
	}
	s.pulls = append(s.pulls, opened)
}

// ClosePullRequest closes an open pull request.
func (s *Server) ClosePullRequest(number int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pulls = slices.DeleteFunc(s.pulls, func(pull pull) bool { return pull.Number == number })
}

// Checks returns the checks posted on a commit.
func (s *Server) Checks(sha string) []Check {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []Check
	for _, check := range s.checks {
		if check.HeadSHA == sha {
			found = append(found, check)
		}
	}
	return found
}

// Comments returns the comments on a pull request that the App posted.
func (s *Server) Comments(pr int) []Comment {
	var own []Comment
	for _, comment := range s.allComments(pr) {
		if comment.App != nil && strconv.Itoa(comment.App.ID) == AppID {
			own = append(own, comment)
		}
	}
	return own
}

func (s *Server) allComments(pr int) []Comment {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := []Comment{}
	for _, comment := range s.comments {
		if comment.pr == pr {
			found = append(found, comment)
		}
	}
	return found
}

// Received returns everything that was sent to the fake: the request lines, headers and bodies.
func (s *Server) Received() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.received.String()
}

// record records each request before anything else can refuse it.
func (s *Server) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		readable := body
		if r.Header.Get("Content-Encoding") == "gzip" {
			if reader, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
				readable, _ = io.ReadAll(reader)
			}
		}

		s.mu.Lock()
		fmt.Fprintf(&s.received, "%s %s\n", r.Method, r.RequestURI)
		_ = r.Header.Write(&s.received)
		// Basic credentials are encoded, which would hide what is in them.
		if user, password, ok := r.BasicAuth(); ok {
			fmt.Fprintf(&s.received, "Decoded credentials: %s:%s\n", user, password)
		}
		fmt.Fprintf(&s.received, "\n%s\n\n", readable)
		down := s.down
		s.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// asApp accepts only requests signed with the App's key.
func (s *Server) asApp(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		key := s.key
		s.mu.Unlock()
		if err := verify(key, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); err != nil {
			reply(w, http.StatusUnauthorized, map[string]string{"message": err.Error()})
			return
		}
		next(w, r)
	}
}

// verify checks a token the way GitHub documents it.
func verify(key *rsa.PublicKey, token string) error {
	parts := strings.Split(token, ".")
	if key == nil || len(parts) != 3 {
		return fmt.Errorf("a JSON web token could not be decoded")
	}
	decode := func(part string, into any) error {
		data, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, into)
	}
	var header struct{ Alg string }
	var claims struct {
		Iss      string
		Iat, Exp int64
	}
	if err := decode(parts[0], &header); err != nil {
		return err
	}
	if err := decode(parts[1], &claims); err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature); err != nil {
		return err
	}
	now := time.Now().Unix()
	if header.Alg != "RS256" || claims.Iss != AppID || claims.Iat > now || claims.Exp <= now || claims.Exp > now+600 {
		return fmt.Errorf("invalid header or claims: %+v %+v", header, claims)
	}
	return nil
}

func (s *Server) getInstallation(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]int{"id": installation})
}

func (s *Server) createToken(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens++
	s.token = fmt.Sprintf("fake-installation-token-%d", s.tokens)
	reply(w, http.StatusCreated, map[string]any{"token": s.token, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
}

func (s *Server) validToken(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token != "" && token == s.token
}

func (s *Server) asInstallation(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
			reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
			return
		}
		next(w, r)
	}
}

func (s *Server) withGitCredentials(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "x-access-token" || !s.validToken(password) {
			w.Header().Set("WWW-Authenticate", "Basic")
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		s.mu.Lock()
		stalled, packs, refused := s.stalled, s.packs, s.refused
		s.mu.Unlock()
		if packs != 0 && r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil || bytes.Contains(body, []byte("command=fetch")) && (len(refused) == 0 ||
				slices.ContainsFunc(refused, func(commit string) bool { return bytes.Contains(body, []byte(commit)) })) {
				http.Error(w, RemoteText, packs)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if stalled {
			<-r.Context().Done()
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) getBranch(bare string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := "refs/heads/" + r.PathValue("branch")
		commit, err := exec.CommandContext(r.Context(), "git", "-C", bare, "rev-parse", "--verify", "--quiet", name).Output()
		if err != nil {
			reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		s.mu.Lock()
		answer := cmp.Or(s.outdated, strings.TrimSpace(string(commit)))
		s.mu.Unlock()
		reply(w, http.StatusOK, map[string]any{"ref": name, "object": map[string]string{"type": "commit", "sha": answer}})
	}
}

func (s *Server) listPulls(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from, to := pageOf(r, len(s.pulls))
	reply(w, http.StatusOK, append([]pull{}, s.pulls[from:to]...))
}

// pageOf returns which part of a list a request asks for.
func pageOf(r *http.Request, length int) (from, to int) {
	number := func(name string, missing int) int {
		if n, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil {
			return n
		}
		return missing
	}
	size := min(number("per_page", 30), 100)
	from = min((number("page", 1)-1)*size, length)
	return from, min(from+size, length)
}

func (s *Server) createCheck(w http.ResponseWriter, r *http.Request) {
	check, ok := readCheck(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	check.ID = len(s.checks) + 1
	check.App.ID, _ = strconv.Atoi(AppID)
	s.checks = append(s.checks, check)
	if s.loseNext {
		s.loseNext = false
		panic(http.ErrAbortHandler)
	}
	reply(w, http.StatusCreated, check)
}

func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	check, ok := readCheck(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.checks {
		if strconv.Itoa(old.ID) != r.PathValue("id") {
			continue
		}
		if strconv.Itoa(old.App.ID) != AppID {
			reply(w, http.StatusForbidden, map[string]string{"message": "Invalid app_id"})
			return
		}
		check.ID, check.App, check.HeadSHA = old.ID, old.App, old.HeadSHA
		s.checks[i] = check
		reply(w, http.StatusOK, check)
		return
	}
	reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func (s *Server) listChecks(w http.ResponseWriter, r *http.Request) {
	found := []Check{}
	for _, check := range s.Checks(r.PathValue("commit")) {
		if name := r.URL.Query().Get("check_name"); name == "" || name == check.Name {
			found = append(found, check)
		}
	}
	from, to := pageOf(r, len(found))
	reply(w, http.StatusOK, map[string]any{"total_count": len(found), "check_runs": found[from:to]})
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) {
	number, _ := strconv.Atoi(r.PathValue("pr"))
	found := s.allComments(number)
	from, to := pageOf(r, len(found))
	reply(w, http.StatusOK, found[from:to])
}

// listAllComments lists the comments on every issue and pull request.
func (s *Server) listAllComments(w http.ResponseWriter, r *http.Request) {
	since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	found := []Comment{}
	for _, comment := range s.comments {
		if !comment.UpdatedAt.Before(since) {
			found = append(found, comment)
		}
	}
	from, to := pageOf(r, len(found))
	reply(w, http.StatusOK, found[from:to])
}

func (s *Server) getPermission(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	permission := s.permissions[r.PathValue("user")]
	s.mu.Unlock()
	if permission == "" {
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	reply(w, http.StatusOK, map[string]string{"permission": permission})
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request) {
	body, ok := readComment(w, r)
	if !ok {
		return
	}
	number, _ := strconv.Atoi(r.PathValue("pr"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.ContainsFunc(s.pulls, func(pull pull) bool { return pull.Number == number }) {
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	id, _ := strconv.Atoi(AppID)
	comment := s.newComment(number, "gruntled[bot]", body, &app{id})
	s.comments = append(s.comments, comment)
	if s.loseNext {
		s.loseNext = false
		panic(http.ErrAbortHandler)
	}
	reply(w, http.StatusCreated, comment)
}

func (s *Server) updateComment(w http.ResponseWriter, r *http.Request) {
	body, ok := readComment(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.comments {
		if strconv.Itoa(old.ID) != r.PathValue("id") {
			continue
		}
		if old.App == nil || strconv.Itoa(old.App.ID) != AppID {
			reply(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
			return
		}
		s.comments[i].Body, s.comments[i].UpdatedAt = body, time.Now().UTC().Truncate(time.Second)
		if s.loseNext {
			s.loseNext = false
			panic(http.ErrAbortHandler)
		}
		reply(w, http.StatusOK, s.comments[i])
		return
	}
	reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

// withIssues refuses requests about issues without the permission.
func (s *Server) withIssues(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		allowed := s.mayUseIssues
		s.mu.Unlock()
		if !allowed {
			reply(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
			return
		}
		next(w, r)
	}
}

// listIssues lists pull requests too, like GitHub does.
func (s *Server) listIssues(w http.ResponseWriter, r *http.Request) {
	type listed struct {
		Issue
		PullRequest *struct{} `json:"pull_request,omitempty"`
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := r.URL.Query().Get("state")
	if state == "" {
		state = "open"
	}
	var found []listed
	for _, pull := range s.pulls {
		if state != "closed" {
			found = append(found, listed{Issue{Number: pull.Number, Title: pull.Title, State: pull.State}, &struct{}{}})
		}
	}
	for _, issue := range s.issues {
		if state == "all" || state == issue.State {
			found = append(found, listed{issue, nil})
		}
	}
	from, to := pageOf(r, len(found))
	reply(w, http.StatusOK, append([]listed{}, found[from:to]...))
}

func (s *Server) createIssue(w http.ResponseWriter, r *http.Request) {
	var issue Issue
	if err := json.NewDecoder(r.Body).Decode(&issue); err != nil || !validIssue(issue) || issue.State != "" {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return
	}
	id, _ := strconv.Atoi(AppID)
	s.mu.Lock()
	defer s.mu.Unlock()
	issue.Number, issue.State, issue.App = firstIssue+len(s.issues), "open", &app{id}
	s.issues = append(s.issues, issue)
	if s.loseNext {
		s.loseNext = false
		panic(http.ErrAbortHandler)
	}
	reply(w, http.StatusCreated, issue)
}

// updateIssue lets an App change any issue, like GitHub does.
func (s *Server) updateIssue(w http.ResponseWriter, r *http.Request) {
	number, _ := strconv.Atoi(r.PathValue("number"))
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.issues, func(issue Issue) bool { return issue.Number == number })
	if i < 0 {
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	// What isn't in the request stays.
	changed := s.issues[i]
	if err := json.NewDecoder(r.Body).Decode(&changed); err != nil || !validIssue(changed) || changed.State != "open" && changed.State != "closed" {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return
	}
	changed.Number, changed.App = number, s.issues[i].App
	s.issues[i] = changed
	reply(w, http.StatusOK, changed)
}

func validIssue(issue Issue) bool {
	return issue.Title != "" && len(issue.Title) <= 256 && len(issue.Body) <= 65536
}

// readComment reads a comment's text from a request and refuses what GitHub would refuse.
func readComment(w http.ResponseWriter, r *http.Request) (body string, ok bool) {
	var comment struct{ Body string }
	if err := json.NewDecoder(r.Body).Decode(&comment); err != nil || comment.Body == "" || len(comment.Body) > 65536 {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return "", false
	}
	return comment.Body, true
}

// readCheck reads a check from a request and refuses what GitHub would refuse.
func readCheck(w http.ResponseWriter, r *http.Request) (check Check, ok bool) {
	err := json.NewDecoder(r.Body).Decode(&check)
	valid := check.Conclusion == "success" || check.Conclusion == "neutral" || check.Conclusion == "failure"
	if err != nil || check.Name == "" || r.Method == http.MethodPost && check.HeadSHA == "" || check.Status != "completed" || !valid ||
		check.Output.Title == "" || check.Output.Summary == "" || len(check.Output.Summary) > 65535 {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return check, false
	}
	return check, true
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) git(t testing.TB, args ...string) string {
	t.Helper()
	identity := []string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}
	return command(t, s.Work, "git", append(identity, args...)...)
}

func command(t testing.TB, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}
	return string(output)
}
