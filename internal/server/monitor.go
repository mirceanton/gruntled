package server

import (
	"context"
	"errors"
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

const (
	// stuck is how much longer than the longest wait between polls a poll may take before the server counts as stuck.
	stuck = 20 * time.Minute
	// scrapeLimit is how long a request for metrics waits. Prometheus gives up after the same time.
	scrapeLimit = 10 * time.Second
)

// clock returns the time that the system says it is, and how long the server has been running. Only the first can be changed.
type clock func() (now time.Time, running time.Duration)

func systemClock() clock {
	started := time.Now()
	return func() (time.Time, time.Duration) {
		now := time.Now()
		return now.Round(0), now.Sub(started)
	}
}

// monitor remembers what the metrics and the health check need, apart from the runs. It is safe for concurrent use.
type monitor struct {
	clock clock
	// longestWait is the longest wait between polls.
	longestWait time.Duration

	mu sync.Mutex
	// started is when the last poll started, in the time that the server has been running.
	started time.Duration
	// worked is when a poll last listed the pull requests, and workedAfter the same in the time that the server has been
	// running. worked is zero if none ever did.
	worked      time.Time
	workedAfter time.Duration
	// scrape is what is being collected for a request, or nil.
	scrape *scrape
}

type scrape struct {
	done chan struct{}
	text []byte
	err  error
}

func newMonitor(pollInterval time.Duration, results string, clock clock) *monitor {
	m := &monitor{clock: clock, longestWait: max(maxWait, pollInterval)}
	now, running := clock()
	m.started = running
	// A restart must not hide how long ago the last poll was. Without this, or if it can't be right, there never was one.
	if status, err := store.ReadServerStatus(results); err == nil && status != nil && !store.InFuture(status.PolledAt, now) {
		m.worked, m.workedAfter = status.PolledAt, running-max(0, now.Sub(status.PolledAt))
	}
	return m
}

func (m *monitor) pollStarts() {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, m.started = m.clock()
}

func (m *monitor) pollWorked() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.worked, m.workedAfter = m.clock()
}

// lastPoll returns when a poll last listed the pull requests. It is zero if none ever did. It is never in the future, even if
// the clock was set back since, because then it would look recent until the clock gets there.
func (m *monitor) lastPoll() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now, running := m.clock(); m.worked.After(now) {
		return now.Add(m.workedAfter - running)
	}
	return m.worked
}

// healthy reports whether a restart would be pointless. So it says nothing about GitHub, a full volume or runs that fail,
// only whether the server still tries.
func (m *monitor) healthy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, running := m.clock()
	return running-m.started <= m.longestWait+stuck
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
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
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
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		text, err := s.collect(r.Context())
		if err != nil {
			// Some of them would say less than the truth, and a scrape that fails raises an alert.
			http.Error(w, "the saved runs or the volumes can't be read", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(text)
	})
	return mux
}

// collect returns the metrics, or an error if that takes too long. A volume that hangs would keep every request, so requests
// share one attempt, and only that one hangs.
func (s *server) collect(ctx context.Context) ([]byte, error) {
	ctx, stop := context.WithTimeout(ctx, scrapeLimit)
	defer stop()
	m := s.monitor
	m.mu.Lock()
	current := m.scrape
	if current == nil {
		current = &scrape{done: make(chan struct{})}
		m.scrape = current
		go func() {
			current.text, current.err = s.metrics()
			m.mu.Lock()
			defer m.mu.Unlock()
			m.scrape = nil
			close(current.done)
		}()
	}
	m.mu.Unlock()
	select {
	case <-current.done:
		return current.text, current.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
