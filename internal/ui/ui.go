// Package ui serves the private web pages. It only reads the results directory, and nothing in it can change anything.
package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	// The image has no time zones of its own, and TZ says which one to show.
	_ "time/tzdata"

	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
)

// stalled is how long a reader can stop reading before the connection is closed.
const stalled = 2 * time.Minute

// Config says what to serve.
type Config struct {
	// Results is the results directory.
	Results string
	// PublicURL is where readers open the UI. It can be empty if they use localhost or an IP address.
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
	handler, err := New(Config{Results: paths.Results, PublicURL: os.Getenv("GRUNTLED_PUBLIC_URL"), Now: time.Now}, logger)
	if err != nil {
		return err
	}
	address := os.Getenv("GRUNTLED_UI_ADDRESS")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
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
	const writable = 2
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
	// failing says whether the last attempt to read the results failed, so that each problem is logged once.
	failing atomic.Bool
}

// New returns the pages. What it writes to log can be public.
func New(config Config, log *slog.Logger) (http.Handler, error) {
	h := &handler{Config: config, log: log}
	if config.PublicURL != "" {
		public, err := url.Parse(config.PublicURL)
		if err != nil || public.Hostname() == "" || public.Scheme != "http" && public.Scheme != "https" ||
			strings.Trim(public.Path, "/") != "" {
			return nil, errors.New("GRUNTLED_PUBLIC_URL must be the URL of the private UI, without a path")
		}
		h.publicHost = strings.ToLower(public.Hostname())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.overview)
	mux.HandleFunc("GET /runs", h.runs)
	mux.HandleFunc("GET /runs/{id}", h.run)
	mux.HandleFunc("GET /assets/{file...}", asset)
	mux.HandleFunc("GET /", h.notFound)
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
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			header.Set("Allow", "GET, HEAD")
			http.Error(w, "The private UI only shows results. It can't change anything.", http.StatusMethodNotAllowed)
			return
		}
		// Health checks use whatever name the container has, and the answer is not private.
		if r.URL.Path == "/healthz" {
			h.health(w)
			return
		}
		if !h.knows(r.Host) {
			http.Error(w, "This address isn't known. Set GRUNTLED_PUBLIC_URL to the URL that readers open, "+
				"and let the reverse proxy pass on the Host header.", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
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
	runs, err := store.OpenRuns(h.Results)
	h.noteReading(err)
	return runs, err
}

func (h *handler) noteReading(err error) {
	if failed := err != nil; h.failing.Swap(failed) != failed {
		if failed {
			h.log.Error("GRUNTLED_RESULTS_DIR can't be read")
		} else {
			h.log.Info("GRUNTLED_RESULTS_DIR can be read again")
		}
	}
}

// view returns what is known right now.
func (h *handler) view(runs *store.Runs) *view {
	v := newView(h.Now(), runs)
	var err error
	v.server, err = store.ReadServerStatus(h.Results)
	v.unreadable = err != nil
	return v
}

func (h *handler) overview(w http.ResponseWriter, _ *http.Request) {
	h.pageOfRuns(w, func(v *view) (string, page) { return "overview", v.page("Overview", "/", v.overview()) })
}

func (h *handler) runs(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	h.pageOfRuns(w, func(v *view) (string, page) {
		return "runs", v.page("Runs", "/runs", v.history(query.Get("kind"), query.Get("result")))
	})
}

// pageOfRuns shows a page about many runs. If one of them can't be read, the page would be wrong without saying so.
func (h *handler) pageOfRuns(w http.ResponseWriter, build func(*view) (name string, content page)) {
	runs, err := h.open()
	if err != nil {
		h.unreadable(w)
		return
	}
	name, content := build(h.view(runs))
	if err := runs.Err(); err != nil {
		h.noteReading(err)
		h.unreadable(w)
		return
	}
	h.render(w, http.StatusOK, name, content)
}

func (h *handler) run(w http.ResponseWriter, r *http.Request) {
	runs, err := h.open()
	if err != nil {
		h.unreadable(w)
		return
	}
	run, err := runs.Get(r.PathValue("id"))
	if errors.Is(err, fs.ErrNotExist) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		h.noteReading(err)
		h.unreadable(w)
		return
	}
	v := h.view(runs)
	body := v.run(run)
	// Texts that were deleted meanwhile look as if they had never been saved.
	if !run.Exists() {
		h.notFound(w, r)
		return
	}
	h.render(w, http.StatusOK, "run", v.page(runTitle(run, v.title(run)), "/runs", body))
}

func (h *handler) notFound(w http.ResponseWriter, _ *http.Request) {
	runs, err := h.open()
	if err != nil {
		runs = &store.Runs{}
	}
	h.render(w, http.StatusNotFound, "problem", h.view(runs).page("Not found", "", statusCard{
		Tone: "quiet", Icon: "search-x", Title: "Nothing here", Text: "There is no such page, or the run has been deleted.",
	}))
}

func (h *handler) unreadable(w http.ResponseWriter) {
	v := newView(h.Now(), &store.Runs{})
	h.render(w, http.StatusServiceUnavailable, "problem", v.page("Results can’t be read", "", statusCard{
		Tone: "bad", Icon: "circle-x", Title: "The results can’t be read",
		Text: "So nothing is known about any run. Check that GRUNTLED_RESULTS_DIR is mounted and that gruntled can read it.",
	}))
}

// render writes a page once all of it is known, so that an error can't leave half of one that looks complete.
func (h *handler) render(w http.ResponseWriter, code int, name string, data page) {
	var out bytes.Buffer
	if err := pages.ExecuteTemplate(&out, name, data); err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(out.Len()))
	w.WriteHeader(code)
	send(w, out.Bytes())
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
