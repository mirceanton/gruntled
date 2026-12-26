// Package github is a fake GitHub for tests: the parts of its API that gruntled uses, and a git remote. It accepts only
// what a GitHub App with a valid key could send, and records every request it gets.
package github

import (
	"bytes"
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
)

// Check is a check run that was posted.
type Check struct {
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

// Server is a running fake.
type Server struct {
	// URL is the API, and GitURL is Repo's git remote.
	URL, GitURL string
	// Work is a clone of Repo. Edit it, then call Push.
	Work string

	mu       sync.Mutex
	key      *rsa.PublicKey
	tokens   int
	token    string
	down     bool
	pulls    []pull
	checks   []Check
	received bytes.Buffer
}

type pull struct {
	Number int    `json:"number"`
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

	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(command(t, dir, "git", "--exec-path")), "git-http-backend"),
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Join(dir, "git"), "GIT_HTTP_EXPORT_ALL=1"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/"+Repo+"/installation", s.asApp(s.getInstallation))
	mux.HandleFunc(fmt.Sprintf("POST /app/installations/%d/access_tokens", installation), s.asApp(s.createToken))
	mux.HandleFunc("GET /repos/"+Repo+"/pulls", s.asInstallation(s.listPulls))
	mux.HandleFunc("POST /repos/"+Repo+"/check-runs", s.asInstallation(s.createCheck))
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
	s.git(t, "commit", "--quiet", "--allow-empty", "--message", "test")
	s.git(t, "push", "--quiet", "--force", "origin", "HEAD")
	return strings.TrimSpace(s.git(t, "rev-parse", "HEAD"))
}

// SetPullRequest opens a pull request, or gives an open one a new commit.
func (s *Server) SetPullRequest(number int, sha string) {
	s.setPull(number, sha, &repo{1, Repo})
}

// SetForkPullRequest opens a pull request from a fork, or from one that has been deleted.
func (s *Server) SetForkPullRequest(number int, sha string, deleted bool) {
	if deleted {
		s.setPull(number, sha, nil)
	} else {
		s.setPull(number, sha, &repo{2, "someone/infrastructure"})
	}
}

func (s *Server) setPull(number int, sha string, from *repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	opened := pull{Number: number, State: "open", Head: ref{SHA: sha, Repo: from}, Base: ref{Ref: "main", Repo: &repo{1, Repo}}}
	for i, pull := range s.pulls {
		if pull.Number == number {
			s.pulls[i] = opened
			return
		}
	}
	s.pulls = append(s.pulls, opened)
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
		next.ServeHTTP(w, r)
	})
}

func (s *Server) listPulls(w http.ResponseWriter, r *http.Request) {
	number := func(name string, missing int) int {
		if n, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil {
			return n
		}
		return missing
	}
	size := min(number("per_page", 30), 100)
	s.mu.Lock()
	defer s.mu.Unlock()
	from := min((number("page", 1)-1)*size, len(s.pulls))
	reply(w, http.StatusOK, append([]pull{}, s.pulls[from:min(from+size, len(s.pulls))]...))
}

func (s *Server) createCheck(w http.ResponseWriter, r *http.Request) {
	var check Check
	err := json.NewDecoder(r.Body).Decode(&check)
	valid := check.Conclusion == "success" || check.Conclusion == "neutral" || check.Conclusion == "failure"
	if err != nil || check.Name == "" || check.HeadSHA == "" || check.Status != "completed" || !valid ||
		check.Output.Title == "" || check.Output.Summary == "" || len(check.Output.Summary) > 65535 {
		reply(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks = append(s.checks, check)
	reply(w, http.StatusCreated, map[string]int{"id": len(s.checks)})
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
