// Package ui serves the private web pages. It only reads the results directory. All that it can change is to ask the server for another
// plan, if it has the directory for that.
package ui

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/clock"
	"github.com/mirceanton/gruntled/internal/health"
	"github.com/mirceanton/gruntled/internal/publicurl"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
)

// stalled is how long a connection can take no more data before it is closed. The system may only take more once the
// reader has read a few hundred kilobytes.
const stalled = 2 * time.Minute

// atOnce is how many pages are built at once. Each can take far more memory while it is built than when it is sent.
const atOnce = 2

// Config says what to serve.
type Config struct {
	// Results is the results directory.
	Results string
	// Requests is the directory for requests to the server. It can be empty. Without write access to it, nothing can be retried.
	Requests string
	// PublicURL is where readers open the UI. It can be empty if they use localhost or an IP address. If it has a path, every
	// page is under that path.
	PublicURL string
	// Now returns the current time, in the time zone to show.
	Now func() time.Time
}

// Run serves the UI until ctx is cancelled. Its configuration comes from the environment. What it writes to log can be
// public: it never contains anything from a run or a request.
func Run(ctx context.Context, log io.Writer) error {
	paths, err := run.ConfigFromEnv(".")
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(log, nil))
	if err := checkAccess(logger, paths.Results); err != nil {
		return err
	}
	handler, err := New(Config{Results: paths.Results, Requests: cmp.Or(os.Getenv("GRUNTLED_REQUESTS_DIR"), store.ServerRequests), PublicURL: os.Getenv("GRUNTLED_PUBLIC_URL"), Now: time.Now}, logger)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address())
	if err != nil {
		return err
	}
	logger.Info("serving the private UI, which has no login of its own", "address", listener.Addr().String())
	server := &http.Server{
		Handler: handler,
		// What net/http logs can contain parts of requests.
		ErrorLog:          slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		// send extends this for as long as the reader keeps reading.
		WriteTimeout:   stalled,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	limited, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if server.Shutdown(limited) != nil {
		_ = server.Close()
	}
	logger.Info("stopped")
	return nil
}

func address() string {
	return cmp.Or(os.Getenv("GRUNTLED_UI_ADDRESS"), "127.0.0.1:8080")
}

// CheckHealth returns an error unless a UI with the same GRUNTLED_UI_ADDRESS is healthy.
func CheckHealth(ctx context.Context) error { return health.Check(ctx, address()) }

// writable is for syscall.Access.
const writable = 2

// checkAccess refuses to start next to gruntled's secrets, because only a mistake can put them there. Other access that
// the UI doesn't need is normal on a laptop, so it only gets a warning.
func checkAccess(log *slog.Logger, results string) error {
	secrets := os.Getenv("GRUNTLED_SECRETS_DIR")
	if secrets == "" {
		secrets = "/secrets"
	}
	if found, err := os.ReadDir(secrets); len(found) > 0 || err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("gruntled ui must not have access to the secrets, so don't mount GRUNTLED_SECRETS_DIR into its container")
	}
	var credentials []string
	for _, variable := range os.Environ() {
		name, value, _ := strings.Cut(variable, "=")
		if value != "" && looksSecret(name) {
			credentials = append(credentials, name)
		}
	}
	if len(credentials) > 0 {
		slices.Sort(credentials)
		log.Warn("the environment seems to hold credentials, which gruntled ui doesn't need", "variables", strings.Join(credentials, ","))
	}
	if syscall.Access(results, writable) == nil {
		log.Warn("GRUNTLED_RESULTS_DIR is writable, which gruntled ui doesn't need. Mount it read-only in a container")
	}
	return nil
}

func looksSecret(name string) bool {
	name = strings.ToUpper(name)
	for _, part := range []string{"SECRET", "TOKEN", "PASSWORD", "PASSPHRASE", "ACCESS_KEY", "API_KEY", "PRIVATE_KEY", "TF_ENCRYPTION"} {
		if strings.Contains(name, part) {
			return name != "GRUNTLED_SECRETS_DIR"
		}
	}
	return false
}

type handler struct {
	Config
	log *slog.Logger
	// publicHost is the host in PublicURL.
	publicHost string
	// base is the path in PublicURL.
	base string
	// pages are the templates, whose links start with the path in PublicURL.
	pages *template.Template
	// problem is why results can't be read, so that each problem is logged once. It is nil if they can.
	mu      sync.Mutex
	problem *problem
	// building has one element for each page that is being built.
	building chan struct{}
}

// answer is a page before it is built.
type answer struct {
	code int
	// name is that of the template.
	name string
	page page
	// location is where to go instead of showing a page. It is a path like in a template.
	location string
}

// problem is about one run, or about the whole results directory if run is empty.
type problem struct{ run string }

// New returns the pages. What it writes to log can be public.
func New(config Config, log *slog.Logger) (http.Handler, error) {
	h := &handler{Config: config, log: log, building: make(chan struct{}, atOnce)}
	if err := clock.CheckZone(); err != nil {
		return nil, err
	}
	if config.PublicURL != "" {
		var err error
		if h.publicHost, h.base, err = publicurl.Parse(config.PublicURL); err != nil {
			return nil, err
		}
	}
	base := h.base
	h.pages = template.Must(pages.Clone()).Funcs(template.FuncMap{"link": func(path string) string { return base + path }})
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base+"/{$}", h.page(h.overview))
	mux.HandleFunc("GET "+base+"/runs", h.page(h.runs))
	mux.HandleFunc("GET "+base+"/runs/{id}", h.page(h.run))
	mux.HandleFunc("POST "+base+"/runs/{id}/retry", h.page(h.retry))
	mux.HandleFunc("GET "+base+"/assets/{file...}", asset)
	mux.HandleFunc("GET /", h.page(h.notFound))
	if base != "" {
		// This also makes ServeMux redirect from the path without a slash.
		mux.HandleFunc("GET "+base+"/", h.page(h.notFound))
	}
	return h.protect(mux), nil
}

// protect adds what every answer needs, and refuses requests that could be an attack.
func (h *handler) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recover() != nil {
				// What was passed to panic could be private.
				h.log.Error("a page couldn't be shown because of a bug in gruntled")
				http.Error(w, "Something went wrong.", http.StatusInternalServerError)
			}
		}()
		header := w.Header()
		// Plans are private and full of untrusted text, so pages can't run, load or send anything of someone else's.
		header.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; "+
			"img-src 'self' data:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		// Other sites learn nothing. This one does, because browsers that say nothing else about where a form comes from need it for that.
		header.Set("Referrer-Policy", "same-origin")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Cache-Control", "no-store")
		retries := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/retry") && h.canRequest()
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !retries {
			header.Set("Allow", "GET, HEAD")
			http.Error(w, "The private UI only shows results. It can't change this.", http.StatusMethodNotAllowed)
			return
		}
		// Health checks use whatever name the container has, and the answer is not private.
		if r.URL.Path == health.Path {
			h.health(w)
			return
		}
		if !h.knows(r.Host) {
			http.Error(w, "This address isn't known. Set GRUNTLED_PUBLIC_URL to the URL that readers open, "+
				"and let the reverse proxy pass on the Host header.", http.StatusMisdirectedRequest)
			return
		}
		// Any website can send a form here through the reader's browser, with the reader's login.
		if http.NewCrossOriginProtection().Check(r) != nil {
			http.Error(w, "This request comes from another website.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// canRequest reports whether the server can be asked for anything.
func (h *handler) canRequest() bool {
	return h.Requests != "" && syscall.Access(h.Requests, writable) == nil
}

// knows reports whether the UI is meant to be reached under this name. Otherwise any website could point its own name at
// a UI that is published on localhost, and read it through the reader's browser.
func (h *handler) knows(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	return host == "localhost" || host == h.publicHost && host != "" || net.ParseIP(host) != nil
}

func (h *handler) health(w http.ResponseWriter) {
	if _, err := h.open(); err != nil {
		http.Error(w, "GRUNTLED_RESULTS_DIR can't be read", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

// open looks up which runs there are, and logs when that isn't possible.
func (h *handler) open() (*store.Runs, error) {
	runs, err := store.OpenRuns(h.Results, h.Now)
	if err != nil {
		h.report(problem{})
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.problem != nil {
		// Being able to list the runs says nothing about one that couldn't be read.
		if _, err := runs.Get(h.problem.run); err == nil || errors.Is(err, fs.ErrNotExist) {
			h.problem = nil
			h.log.Info("GRUNTLED_RESULTS_DIR can be read again")
		}
	}
	return runs, nil
}

// report logs a problem, unless there already is one.
func (h *handler) report(p problem) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.problem == nil {
		h.problem = &p
		h.log.Error("GRUNTLED_RESULTS_DIR can't be read")
	}
}

// view returns what is known right now.
func (h *handler) view(runs *store.Runs) *view {
	v := newView(h.Now(), runs)
	if h.canRequest() {
		v.requests = h.Requests
	}
	var err error
	v.server, err = store.ReadServerStatus(h.Results)
	if v.server != nil && store.InFuture(v.server.PolledAt, v.now) {
		// Otherwise the server would never look silent.
		v.server, err = nil, errors.New("status.json is from the future")
	}
	v.unreadable = err != nil
	return v
}

func (h *handler) overview(*http.Request) answer {
	return h.pageOfRuns(func(v *view) (string, page) { return "overview", v.page("Overview", "/", v.overview()) })
}

func (h *handler) runs(r *http.Request) answer {
	query := r.URL.Query()
	return h.pageOfRuns(func(v *view) (string, page) {
		return "runs", v.page("Runs", "/runs", v.history(query.Get("kind"), query.Get("result")))
	})
}

// pageOfRuns shows a page about many runs. If one of them can't be read, the page would be wrong without saying so.
func (h *handler) pageOfRuns(build func(*view) (name string, content page)) answer {
	runs, err := h.open()
	if err != nil {
		return h.unreadable()
	}
	name, content := build(h.view(runs))
	if run := runs.Unreadable(); run != "" {
		h.report(problem{run})
		return h.unreadable()
	}
	return answer{code: http.StatusOK, name: name, page: content}
}

func (h *handler) run(r *http.Request) answer {
	runs, err := h.open()
	if err != nil {
		return h.unreadable()
	}
	run, err := runs.Get(r.PathValue("id"))
	if errors.Is(err, fs.ErrNotExist) {
		return h.notFound(r)
	}
	if err != nil {
		h.report(problem{r.PathValue("id")})
		return h.unreadable()
	}
	v := h.view(runs)
	body := v.run(run)
	// Texts that were deleted meanwhile look as if they had never been saved.
	if !run.Exists() {
		return h.notFound(r)
	}
	return answer{code: http.StatusOK, name: "run", page: v.page(runTitle(run, v.title(run)), "/runs", body)}
}

// retry asks the server for another plan. Asking twice changes nothing.
func (h *handler) retry(r *http.Request) answer {
	runs, err := h.open()
	if err != nil {
		return h.unreadable()
	}
	run, err := runs.Get(r.PathValue("id"))
	if errors.Is(err, fs.ErrNotExist) {
		return h.notFound(r)
	}
	if err != nil {
		h.report(problem{r.PathValue("id")})
		return h.unreadable()
	}
	v := h.view(runs)
	button := v.retry(run)
	if button == nil {
		return answer{code: http.StatusConflict, name: "problem", page: v.page("Can’t be retried", "", statusCard{
			Tone: "quiet", Icon: "ban", Title: "This run can’t be retried",
			Text: "Only the last plan of an open pull request’s newest commit can, and there may be a newer one by now.",
		})}
	}
	if !button.Requested {
		if err := store.RequestRetry(h.Requests, run.ID); err != nil {
			h.log.Error("GRUNTLED_REQUESTS_DIR can't be written to")
			return answer{code: http.StatusServiceUnavailable, name: "problem", page: v.page("Can’t be retried", "", statusCard{
				Tone: "bad", Icon: "circle-x", Title: "The server couldn’t be asked", Text: "GRUNTLED_REQUESTS_DIR can’t be written to. The volume may be full.",
			})}
		}
	}
	return answer{location: "/runs/" + run.ID}
}

func (h *handler) notFound(*http.Request) answer {
	runs, err := h.open()
	if err != nil {
		runs = &store.Runs{}
	}
	return answer{code: http.StatusNotFound, name: "problem", page: h.view(runs).page("Not found", "", statusCard{
		Tone: "quiet", Icon: "search-x", Title: "Nothing here", Text: "There is no such page, or the run has been deleted.",
	})}
}

func (h *handler) unreadable() answer {
	v := newView(h.Now(), &store.Runs{})
	return answer{code: http.StatusServiceUnavailable, name: "problem", page: v.page("Results can’t be read", "", statusCard{
		Tone: "bad", Icon: "circle-x", Title: "The results can’t be read",
		Text: "So nothing is known about any run. Check that GRUNTLED_RESULTS_DIR is mounted and that gruntled can read it.",
	})}
}

// page sends a page once all of it is built, so that an error can't leave half of one that looks complete.
func (h *handler) page(content func(*http.Request) answer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case h.building <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		a, data := h.build(content, r)
		if a.location != "" {
			http.Redirect(w, r, h.base+a.location, http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(a.code)
		send(w, data)
	}
}

// build makes room for the next page when it is done, whatever happens.
func (h *handler) build(content func(*http.Request) answer, r *http.Request) (a answer, data []byte) {
	defer func() { <-h.building }()
	if a = content(r); a.location != "" {
		return a, nil
	}
	var out bytes.Buffer
	if err := h.pages.ExecuteTemplate(&out, a.name, a.page); err != nil {
		panic(err)
	}
	return a, out.Bytes()
}

// send writes a page of any size to a reader of any speed. Only one who has stopped reading is cut off.
func send(w http.ResponseWriter, data []byte) {
	control := http.NewResponseController(w)
	for part := range slices.Chunk(data, 64<<10) {
		// Not every ResponseWriter has deadlines, and then there is none to extend.
		_ = control.SetWriteDeadline(time.Now().Add(stalled))
		if _, err := w.Write(part); err != nil {
			return
		}
	}
}
