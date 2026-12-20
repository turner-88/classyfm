package tiktok

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const (
	liveBody    = `{"data":{"liveRoom":{"status":2,"title":"Morning show"}}}`
	offlineBody = `{"data":{"liveRoom":{"status":4,"title":"Morning show"}}}`
)

// newTestService returns a service pointed at a local server that answers every
// probe with whatever body currently holds.
func newTestService(t *testing.T, initial string) (s *Service, body *atomic.Value, hits *atomic.Int32) {
	t.Helper()
	body, hits = &atomic.Value{}, &atomic.Int32{}
	body.Store(initial)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(srv.Close)
	s = NewService()
	s.endpoint = srv.URL
	return s, body, hits
}

// settle waits for the in-flight refresh, if any, to land.
func settle(t *testing.T, s *Service) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		s.mu.Lock()
		busy := s.refreshing
		s.mu.Unlock()
		if !busy {
			return
		}
	}
	t.Fatal("refresh never finished")
}

// age moves the service's clock readings d into the past.
func age(s *Service, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempted = s.attempted.Add(-d)
	s.checked = s.checked.Add(-d)
}

func prime(t *testing.T, s *Service, handle string) {
	t.Helper()
	if got := s.Status(context.Background(), handle); got != (Status{}) {
		t.Fatalf("cold Status = %+v, want offline", got)
	}
	settle(t, s)
}

func wantCurrent(t *testing.T, s *Service, want Status) {
	t.Helper()
	if got := s.Current(); got != want {
		t.Fatalf("Current = %+v, want %+v", got, want)
	}
}

var onAir = Status{Live: true, Title: "Morning show"}

func TestProbeResults(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want Status
	}{
		"live":                     {liveBody, onAir},
		"ended drops stale title":  {offlineBody, Status{}},
		"unknown account":          {`{"data":null}`, Status{}},
		"empty body, never probed": {"", Status{}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := newTestService(t, tc.body)
			prime(t, s, "classyfm")
			wantCurrent(t, s, tc.want)
		})
	}
}

// Polling alone must notice a stream ending; no page render happens in between.
func TestCurrentRefreshes(t *testing.T) {
	s, body, hits := newTestService(t, liveBody)
	prime(t, s, "classyfm")
	wantCurrent(t, s, onAir)
	if n := hits.Load(); n != 1 {
		t.Fatalf("%d probes within one TTL, want 1", n)
	}

	body.Store(offlineBody)
	age(s, s.ttl)
	s.Current()
	settle(t, s)
	wantCurrent(t, s, Status{})
}

func TestFailedProbeKeepsLastResultUntilMaxAge(t *testing.T) {
	s, body, hits := newTestService(t, liveBody)
	prime(t, s, "classyfm")

	body.Store("")
	age(s, s.ttl)
	s.Current()
	settle(t, s)
	wantCurrent(t, s, onAir)
	if n := hits.Load(); n != 2 {
		t.Fatalf("%d probes, want 2: a failure must count as an attempt", n)
	}

	age(s, maxAge)
	wantCurrent(t, s, Status{})
	settle(t, s)
}

func TestHandleChangeDropsState(t *testing.T) {
	s, body, hits := newTestService(t, liveBody)
	prime(t, s, "classyfm")
	wantCurrent(t, s, onAir)

	body.Store(offlineBody)
	prime(t, s, "other")
	wantCurrent(t, s, Status{})

	// Link removed in the admin: nothing left to watch, so nothing is probed.
	before := hits.Load()
	s.Status(context.Background(), "")
	age(s, s.ttl)
	wantCurrent(t, s, Status{})
	settle(t, s)
	if n := hits.Load(); n != before {
		t.Fatalf("probed %d more times with no handle", n-before)
	}
}
