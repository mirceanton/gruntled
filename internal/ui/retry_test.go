package ui_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/ui"
)

const button = `<form method="post" action="/some/repo/runs/`

// withRequests returns a UI under a path that can ask the server for something, and the directory for that.
func (r results) withRequests(t *testing.T) (handler http.Handler, dir string) {
	t.Helper()
	dir = t.TempDir()
	handler, err := ui.New(ui.Config{Results: r.dir, Requests: dir, PublicURL: "https://gruntled.example.invalid/some/repo",
		Now: func() time.Time { return now }}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return handler, dir
}

func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, entry := range entries {
		all = append(all, entry.Name())
	}
	return strings.Join(all, " ")
}

func TestRetry(t *testing.T) {
	r, plan, apply := mocks(t)
	handler, dir := r.withRequests(t)
	page := func(id string) string {
		t.Helper()
		w := request(handler, http.MethodGet, "/some/repo/runs/"+id)
		if w.Code != 200 {
			t.Fatalf("got %d", w.Code)
		}
		return w.Body.String()
	}
	if !strings.Contains(page(plan), button+plan+`/retry"`) {
		t.Error("the button is missing")
	}
	if strings.Contains(page(apply), button) {
		t.Error("an apply has the button")
	}
	// Asking twice is like asking once.
	for range 2 {
		w := request(handler, http.MethodPost, "/some/repo/runs/"+plan+"/retry")
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/some/repo/runs/"+plan {
			t.Errorf("got %d to %q", w.Code, w.Header().Get("Location"))
		}
		if got := names(t, dir); got != "retry-"+plan {
			t.Errorf("got requests %q", got)
		}
	}
	inOrder(t, page(plan), "Retry requested", "View on GitHub")
	if strings.Contains(page(plan), button) {
		t.Error("the button is still there")
	}
}

func TestWhatCannotBeRetried(t *testing.T) {
	r := newResults(t)
	save := func(pr, minute int, head, status, why string) string {
		return r.save(t, savedRun{kind: "plan", status: status, pr: pr, title: "x", head: head, start: at(26, 9, minute), notPlanned: why, log: "x\n"})
	}
	old := save(1, 1, "a1", "failed", "")
	newest := save(1, 2, "a1", "failed", "")
	outdated := save(2, 3, "b0", "failed", "")
	unsaved := save(3, 4, "c1", "failed", "unsaved_state")
	retried := save(4, 5, "d1", "failed", "")
	closed := save(5, 6, "e1", "failed", "")
	skipped := save(6, 7, "f1", "failed", "")
	gaveUp := save(7, 8, "a7", "failed", "gave_up")
	interrupted := save(8, 9, "a8", "interrupted", "")
	r.serverStatus(t, now, nil, "pull_requests", []map[string]any{
		{"number": 1, "title": "x", "head": "a1"}, {"number": 2, "title": "x", "head": "b1"}, {"number": 3, "title": "x", "head": "c1"},
		{"number": 4, "title": "x", "head": "d1", "retried": retried}, {"number": 6, "title": "x", "head": "f1", "skipped": "other_branch"},
		{"number": 7, "title": "x", "head": "a7"}, {"number": 8, "title": "x", "head": "a8"},
	})
	handler, dir := r.withRequests(t)
	for id, can := range map[string]bool{old: false, newest: true, outdated: false, unsaved: false, retried: false, closed: false, skipped: false,
		gaveUp: true, interrupted: false} {
		if page := request(handler, http.MethodGet, "/some/repo/runs/"+id).Body.String(); strings.Contains(page, button) != can {
			t.Errorf("%s: the button is there: %t", id, !can)
		}
		want := map[bool]int{true: http.StatusSeeOther, false: http.StatusConflict}[can || id == retried]
		if w := request(handler, http.MethodPost, "/some/repo/runs/"+id+"/retry"); w.Code != want {
			t.Errorf("%s: got %d, want %d", id, w.Code, want)
		}
	}
	if got := names(t, dir); got != "retry-"+newest+" retry-"+gaveUp {
		t.Errorf("got requests %q", got)
	}
	inOrder(t, request(handler, http.MethodGet, "/some/repo/").Body.String(), "Open pull requests", "#4 x", "Waiting to be planned again", "Recent runs")
	for _, id := range []string{"..", "%2e%2e%2fx", "20260101T000000Z-plan-pr1"} {
		if w := request(handler, http.MethodPost, "/some/repo/runs/"+id+"/retry"); w.Code == http.StatusSeeOther {
			t.Errorf("%s: got %d", id, w.Code)
		}
	}
}

// A website must not be able to use the reader's login.
func TestRetryOnlyFromThisSite(t *testing.T) {
	r, plan, _ := mocks(t)
	handler, dir := r.withRequests(t)
	post := func(host string, headers ...string) int {
		request := httptest.NewRequest(http.MethodPost, "/some/repo/runs/"+plan+"/retry", nil)
		request.Host = host
		for i := 0; i < len(headers); i += 2 {
			request.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, request)
		return w.Code
	}
	const host = "gruntled.example.invalid"
	for _, headers := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}, {"Origin", "https://evil.example"}, {"Origin", "null"}} {
		if code := post(host, headers...); code != http.StatusForbidden {
			t.Errorf("%v: got %d", headers, code)
		}
	}
	if code := post("evil.example", "Sec-Fetch-Site", "same-origin"); code != http.StatusMisdirectedRequest {
		t.Errorf("got %d for an unknown host", code)
	}
	if got := names(t, dir); got != "" {
		t.Errorf("got requests %q", got)
	}
	// Browsers leave out Sec-Fetch-Site without HTTPS.
	for _, test := range [][]string{{host, "Sec-Fetch-Site", "same-origin"}, {"192.0.2.1:8080", "Origin", "http://192.0.2.1:8080"}} {
		if code := post(test[0], test[1:]...); code != http.StatusSeeOther {
			t.Errorf("%v: got %d", test, code)
		}
	}
}

// Without the directory, or if it can't be written to, nothing can be changed.
func TestNoRetryWithoutTheDirectory(t *testing.T) {
	r, plan, _ := mocks(t)
	handler, dir := r.withRequests(t)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(request(handler, http.MethodGet, "/some/repo/runs/"+plan).Body.String(), button) {
		t.Error("the button is there")
	}
	if w := request(handler, http.MethodPost, "/some/repo/runs/"+plan+"/retry"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("got %d", w.Code)
	}
}
