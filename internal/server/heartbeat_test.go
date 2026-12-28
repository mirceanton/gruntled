package server_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/server"
)

// heartbeatToken stands for the secret part of the address.
const heartbeatToken = "FAKE-HEARTBEAT-TOKEN"

// monitoringService is what an outside service that waits for heartbeats does. answer can be nil.
func monitoringService(t *testing.T, answer http.HandlerFunc) (beats *atomic.Int32) {
	t.Helper()
	beats = new(atomic.Int32)
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/ping/"+heartbeatToken {
			beats.Add(1)
		}
		if answer != nil {
			answer(w, r)
		}
	}))
	t.Cleanup(service.Close)
	t.Setenv("GRUNTLED_HEARTBEAT_URL", service.URL+"/ping/"+heartbeatToken)
	return beats
}

func (e *environment) lastProblem(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.work, "last-problem.txt"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestHeartbeatFollowsPollsThatWork(t *testing.T) {
	e := setUp(t)
	beats := monitoringService(t, nil)
	e.start(t)
	eventually(t, "heartbeats", func() bool { return beats.Load() > 2 })

	e.github.SetDown(true)
	eventually(t, "a poll that fails", func() bool { return strings.Contains(e.log.String(), "GitHub is unavailable, waiting") })
	time.Sleep(50 * time.Millisecond)
	before := beats.Load()
	time.Sleep(200 * time.Millisecond)
	if after := beats.Load(); after != before {
		t.Errorf("got %d heartbeats without GitHub", after-before)
	}
	e.github.SetDown(false)
	eventually(t, "another heartbeat", func() bool { return beats.Load() > before })
}

// The address can hold a token, so nothing may repeat it, whatever goes wrong.
func TestHeartbeatAddressStaysSecret(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the heartbeat was redirected, with referer %q", r.Referer())
	}))
	t.Cleanup(elsewhere.Close)
	for name, answer := range map[string]http.HandlerFunc{
		"refused": func(w http.ResponseWriter, r *http.Request) { http.Error(w, r.URL.String(), http.StatusNotFound) },
		"broken":  func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		// Another host would learn the address from the Referer header.
		"redirected":  func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL, http.StatusFound) },
		"unreachable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			monitoringService(t, answer)
			if answer == nil {
				t.Setenv("GRUNTLED_HEARTBEAT_URL", "http://"+heartbeatToken+".invalid/"+heartbeatToken)
			}
			e.start(t)
			eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "could not send a heartbeat") })
			e.waitForPoll(t)
			e.waitForPoll(t)
			if n := strings.Count(e.log.String(), "could not send a heartbeat"); n != 1 {
				t.Errorf("reported %d times", n)
			}
			for where, text := range map[string]string{"the log": e.log.String(), "the metrics": e.metrics(t), "last-problem.txt": e.lastProblem(t)} {
				if strings.Contains(text, heartbeatToken) {
					t.Errorf("%s contains the address:\n%s", where, text)
				}
			}
		})
	}
}

func TestSlowHeartbeatDelaysNoPoll(t *testing.T) {
	e := setUp(t)
	release := make(chan struct{})
	beats := monitoringService(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	stop := e.start(t)
	eventually(t, "a heartbeat", func() bool { return beats.Load() > 0 })
	started := time.Now()
	e.check(t, e.open(t, 1))
	stop()
	if took := time.Since(started); took > 8*time.Second || beats.Load() != 1 {
		t.Errorf("a plan and the stop took %s with %d heartbeats", took, beats.Load())
	}
}

func TestInvalidHeartbeatAddress(t *testing.T) {
	setUp(t)
	for _, address := range []string{heartbeatToken, "ftp://example.invalid/" + heartbeatToken, "https:///" + heartbeatToken, "https://example.invalid/%zz" + heartbeatToken} {
		t.Setenv("GRUNTLED_HEARTBEAT_URL", address)
		if err := server.Run(t.Context(), &syncBuffer{}); err == nil || !strings.Contains(err.Error(), "GRUNTLED_HEARTBEAT_URL") || strings.Contains(err.Error(), heartbeatToken) {
			t.Errorf("got error %v", err)
		}
	}
}
