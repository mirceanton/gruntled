package ui_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/ui"
)

type syncBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

// setUp sets a clean environment for ui.Run.
func setUp(t *testing.T, results, secrets string) {
	t.Helper()
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		if name != "PATH" && name != "HOME" && name != "TMPDIR" {
			// Setenv restores the old value after the test.
			t.Setenv(name, "")
		}
	}
	t.Setenv("GRUNTLED_RESULTS_DIR", results)
	t.Setenv("GRUNTLED_SECRETS_DIR", secrets)
	t.Setenv("GRUNTLED_UI_ADDRESS", "127.0.0.1:0")
}

// serve runs the UI until the test ends, and returns its URL and log.
func serve(t *testing.T) (url string, log *syncBuffer) {
	t.Helper()
	log = &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ui.Run(ctx, log) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the UI failed: %v", err)
		}
	})
	address := regexp.MustCompile(`address=(\S+)`)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if found := address.FindStringSubmatch(log.String()); found != nil {
			return "http://" + found[1], log
		}
	}
	t.Fatalf("the UI didn't start: %s", log)
	return "", nil
}

func TestServesTheResults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	r, plan, _ := mocks(t)
	if err := os.Chmod(r.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.dir, 0o700) })
	setUp(t, r.dir, filepath.Join(t.TempDir(), "none"))
	url, log := serve(t)
	response, err := http.Get(url + "/runs/" + plan)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(body), "guest-to-lan") {
		t.Errorf("got %d, %v", response.StatusCode, err)
	}
	if strings.Contains(log.String(), "WARN") || strings.Contains(log.String(), plan) || !strings.Contains(log.String(), "no login") {
		t.Errorf("got log %s", log)
	}
}

func TestWarnsAboutAccessItDoesNotNeed(t *testing.T) {
	setUp(t, t.TempDir(), t.TempDir())
	t.Setenv("AWS_SECRET_ACCESS_KEY", "the-value")
	_, log := serve(t)
	if !strings.Contains(log.String(), "GRUNTLED_RESULTS_DIR is writable") || !strings.Contains(log.String(), "variables=AWS_SECRET_ACCESS_KEY") {
		t.Errorf("got log %s", log)
	}
	if strings.Contains(log.String(), "the-value") {
		t.Error("the log contains a credential")
	}
}

func TestRefusesToStart(t *testing.T) {
	secrets := t.TempDir()
	if err := os.Mkdir(filepath.Join(secrets, "terragrunt"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct{ variable, value, want string }{
		"with the secrets":     {"GRUNTLED_SECRETS_DIR", secrets, "must not have access to the secrets"},
		"with a strange path":  {"GRUNTLED_PUBLIC_URL", "https://example.invalid/{id}", "the path in GRUNTLED_PUBLIC_URL"},
		"without a URL":        {"GRUNTLED_PUBLIC_URL", "example.invalid", "must be the URL"},
		"with a wrong address": {"GRUNTLED_UI_ADDRESS", "nowhere", "address"},
	} {
		t.Run(name, func(t *testing.T) {
			setUp(t, t.TempDir(), t.TempDir())
			t.Setenv(test.variable, test.value)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := ui.Run(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v", err)
			}
		})
	}
}
