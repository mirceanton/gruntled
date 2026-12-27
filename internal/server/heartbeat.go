package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/mirceanton/gruntled/internal/reason"
)

// heartbeatLimit is how long one heartbeat may take.
const heartbeatLimit = 10 * time.Second

// heartbeatURL checks the address of GRUNTLED_HEARTBEAT_URL. It can hold a token, so no error may repeat it.
func heartbeatURL(address string) error {
	if parsed, err := url.Parse(address); address != "" && (err != nil || parsed.Hostname() == "" || parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("GRUNTLED_HEARTBEAT_URL must be an http or https URL")
	}
	return nil
}

// sendHeartbeats tells an outside service about each poll that worked, until ctx is cancelled. If one takes long, polls go on, and
// all that worked meanwhile are one heartbeat.
func (s *server) sendHeartbeats(ctx context.Context) {
	client := http.Client{
		Timeout: heartbeatLimit,
		// A redirect would tell the address to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	problems := make(reported)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.beat:
		}
		var current []problem
		if why := beat(ctx, &client, s.config.heartbeatURL); why != "" && ctx.Err() == nil {
			current = append(current, problem{"heartbeat", "could not send a heartbeat", reason.New(why), nil})
		}
		problems.update(s, current, true)
	}
}

// beat sends one heartbeat, and returns why that failed. This is all that may be said about it, because errors of net/http name the
// address.
func beat(ctx context.Context, client *http.Client, address string) (why string) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "GRUNTLED_HEARTBEAT_URL can't be used"
	}
	request.Header.Set("User-Agent", "gruntled")
	response, err := client.Do(request)
	if err != nil {
		if timeout := new(url.Error); errors.As(err, &timeout) && timeout.Timeout() {
			return fmt.Sprintf("GRUNTLED_HEARTBEAT_URL didn't answer within %s", heartbeatLimit)
		}
		return "GRUNTLED_HEARTBEAT_URL can't be reached"
	}
	_ = response.Body.Close()
	if response.StatusCode/100 != 2 {
		return fmt.Sprintf("GRUNTLED_HEARTBEAT_URL answered with status %d", response.StatusCode)
	}
	return ""
}
