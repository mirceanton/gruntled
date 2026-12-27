package ui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// save17 saves a plan of 17 units with a text of 1 MiB each.
func save17(t *testing.T, r results, minute int, text string) string {
	t.Helper()
	var units []unit
	for i := range 17 {
		units = append(units, unit{name: string(rune('a' + i)), status: "changes", counts: counts{"destroy": 1}, plan: strings.Repeat(text, (1<<20)/len(text))})
	}
	return r.save(t, savedRun{kind: "plan", status: "succeeded", start: at(26, 9, minute), units: units})
}

// The limit is for what a page becomes, which decides how much memory it takes, because a plan of short lines or special characters grows a lot.
func TestPagesFitInMemory(t *testing.T) {
	r := newResults(t)
	handler := r.handler(t, io.Discard)
	for i, text := range []string{"+\n", "+ \n- \n", ".\n", "\x00", "<", "\"\n", "a", "\u202e\u202d"} {
		id := save17(t, r, i, text)
		w := request(handler, http.MethodGet, "/runs/"+id)
		if size := w.Body.Len(); w.Code != 200 || size > 20<<20 {
			t.Errorf("%q: got %d with %d MiB", text, w.Code, size>>20)
		}
		// Every unit is still there, and says what isn't.
		if n := strings.Count(w.Body.String(), "1 destroy"); n < 17 || !strings.Contains(w.Body.String(), "too long to show in full") {
			t.Errorf("%q: %d units", text, n)
		}
	}
}

// Only a reader who has stopped reading is cut off.
func TestSlowReader(t *testing.T) {
	r := newResults(t)
	id := save17(t, r, 0, "a line of a plan\n")
	server := httptest.NewUnstartedServer(r.handler(t, io.Discard))
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	defer server.Close()
	response, err := http.Get(server.URL + "/runs/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	time.Sleep(500 * time.Millisecond)
	if data, err := io.ReadAll(response.Body); err != nil || !strings.HasSuffix(strings.TrimSpace(string(data)), "</html>") {
		t.Errorf("the page ends after %d bytes: %v", len(data), err)
	}
}
