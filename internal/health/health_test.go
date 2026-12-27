package health_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mirceanton/gruntled/internal/health"
)

func TestCheck(t *testing.T) {
	// A proxy must not be asked about this machine.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	for code, healthy := range map[int]bool{200: true, 503: false, 404: false, 302: false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				code = http.StatusTeapot
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(code)
		}))
		_, port, err := net.SplitHostPort(server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{"127.0.0.1", "", "0.0.0.0"} {
			if err := health.Check(t.Context(), host+":"+port); (err == nil) != healthy {
				t.Errorf("%d on %q: got %v", code, host, err)
			}
		}
		server.Close()
		if health.Check(t.Context(), "127.0.0.1:"+port) == nil {
			t.Error("healthy although nothing listens")
		}
	}
	if health.Check(t.Context(), "nowhere") == nil {
		t.Error("healthy without a port")
	}
}
