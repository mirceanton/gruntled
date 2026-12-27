package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/health"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/store"
)

// stuck is how much longer than the longest wait between polls a poll may take before the server counts as stuck.
const stuck = 20 * time.Minute

// monitor remembers what the metrics and the health check need, apart from what is on disk. It is safe for concurrent use.
type monitor struct {
	// longestWait is the longest wait between polls.
	longestWait time.Duration

	// mu protects started, when the last poll started, and worked, when one last listed the pull requests.
	mu              sync.Mutex
	started, worked time.Time
	// scraping protects runs. It is held while files are read, which must not hold up polls or the health check.
	scraping sync.Mutex
	// runs holds what is known about runs that are over, by ID, so that not every scrape reads all of them.
	runs map[string]finishedRun
}

func newMonitor(config config) *monitor {
	m := &monitor{longestWait: max(maxWait, config.pollInterval), started: time.Now(), runs: map[string]finishedRun{}}
	// A restart must not hide how long ago the last poll was. Without this, or if it can't be right, there never was one.
	if status, err := store.ReadServerStatus(config.run.Results); err == nil && status != nil && !status.PolledAt.After(time.Now()) {
		m.worked = status.PolledAt
	}
	return m
}

func (m *monitor) pollStarts() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started = time.Now()
}

func (m *monitor) pollWorked() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.worked = time.Now()
}

// lastPoll returns when a poll last listed the pull requests. It is zero if none ever did.
func (m *monitor) lastPoll() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.worked
}

// healthy reports whether a restart would be pointless. So it says nothing about GitHub, a full volume or runs that fail,
// only whether the server still tries.
func (m *monitor) healthy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Since(m.started) <= m.longestWait+stuck
}

func metricsAddress() string { return setting("METRICS_ADDRESS", "127.0.0.1:8081") }

// CheckHealth returns an error unless a server with the same GRUNTLED_METRICS_ADDRESS is healthy.
func CheckHealth(ctx context.Context) error { return health.Check(ctx, metricsAddress()) }

func listen(ctx context.Context, address string) (net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, reason.Wrap("GRUNTLED_METRICS_ADDRESS can't be used", err)
	}
	return listener, nil
}

// serve answers requests for metrics and health until stop is called. It goes on while the server shuts down.
func (s *server) serve(listener net.Listener) (stop func()) {
	s.log.Info("serving metrics", "address", listener.Addr().String())
	server := &http.Server{
		Handler: s.monitoring(),
		// What net/http logs can contain parts of requests.
		ErrorLog:       slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := server.Serve(listener); err != http.ErrServerClosed {
			// Metrics that are gone raise an alert, and the health check fails.
			s.report("metrics are no longer served", reason.Wrap("GRUNTLED_METRICS_ADDRESS can't be used", err))
		}
	}()
	return func() {
		_ = server.Close()
		<-served
	}
}

// monitoring answers requests. Nothing else may be added: results and the log are private, and this port has no login.
func (s *server) monitoring() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+health.Path, func(w http.ResponseWriter, _ *http.Request) {
		if !s.monitor.healthy() {
			http.Error(w, "the server has stopped polling", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		text, err := s.metrics()
		if err != nil {
			// Some of them would say less than the truth, and a scrape that fails raises an alert.
			http.Error(w, "the saved runs can't be read", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(text)
	})
	return mux
}
