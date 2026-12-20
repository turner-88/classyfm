// Package tiktok reports whether the station's TikTok account is broadcasting
// right now, so the floating card's live action can reflect reality instead of
// always pointing at a room that is usually empty.
//
// The source is TikTok's own live-room endpoint, api-live/user/room. It needs no
// cookies, token or API key, and is the only viable option: the public
// /@handle/live HTML page is served behind a WAF challenge to anything that
// isn't a real browser, so scraping it returns a "Please wait..." shell rather
// than markup.
package tiktok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// liveStatus is the value liveRoom.status takes while a broadcast is running.
// Anything else - 4 is what an account that has finished a stream reports -
// means offline. Only this exact value may be trusted; see the Title caveat on
// Status.
const liveStatus = 2

// defaultEndpoint is TikTok's live-room lookup. aid=1988 is the web client's app
// id and sourceType=54 is the profile-page source; both are required, and the
// response is an error envelope without them.
const defaultEndpoint = "https://www.tiktok.com/api-live/user/room/"

// userAgent identifies the station in the conventional crawler form. The exact
// shape matters: TikTok answers User-Agents it doesn't care for - a bare
// "ClassyFM-Web/1.0" among them - with a 200 and an empty body.
const userAgent = "Mozilla/5.0 (compatible; ClassyFM-Web/1.0; +https://classyfm.co.id)"

// maxAge is how long the last successful probe is trusted. It is long enough to
// ride out a few failed probes mid-broadcast, and short enough that a lasting
// failure, or a quiet spell with no readers, can't keep an ended stream on air.
const maxAge = 5 * time.Minute

// Status is one live-state snapshot for a single handle. The zero value is
// offline, which is also what an undeterminable state reads as.
type Status struct {
	Live bool
	// Title is the live room's title, and is only ever populated when Live.
	// TikTok keeps serving the *previous* room's title, cover and viewer count
	// long after a stream ends (verified across several large accounts, all
	// reporting a populated title alongside status 4), so none of that metadata
	// means anything on its own.
	Title string
}

// Service caches the live state of one TikTok handle.
//
// Unlike radio.Service this is deliberately stale-while-revalidate rather than a
// blocking read-through cache: the floating card sits in the shared layout, so
// every public page render asks for this value, and a blocking refresh would
// make one visitor per TTL wait out the HTTP timeout on a third-party host
// before their page rendered. Page rendering never blocks on TikTok.
//
// Live is only reported when TikTok has confirmed it within maxAge. A cold cache
// or a probe that keeps failing reads as offline: a "Watch live" button that
// stays lit after the stream has ended is worse than one that is missing, and
// the failure is logged on every attempt.
type Service struct {
	ttl      time.Duration
	client   *http.Client
	endpoint string

	mu         sync.Mutex
	handle     string // cache key; a different handle invalidates what's cached
	cached     Status
	checked    time.Time // last successful probe; what maxAge is measured from
	attempted  time.Time // last probe started, successful or not; what ttl is measured from
	refreshing bool      // one in-flight refresh at a time, however many readers there are
}

// NewService builds a live-state service. The handle is supplied per call rather
// than at construction because it is admin-managed (see /admin/media) and can
// change without a restart.
func NewService() *Service {
	return &Service{
		ttl:      60 * time.Second,
		client:   &http.Client{Timeout: 6 * time.Second},
		endpoint: defaultEndpoint,
	}
}

// Status returns what is currently known about handle (the bare uniqueId, no
// leading "@"), kicking off a background refresh when that is stale. It never
// blocks on the network. An empty handle - no TikTok link configured - drops
// whatever was being watched.
func (s *Service) Status(ctx context.Context, handle string) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle != handle {
		s.handle, s.cached = handle, Status{}
		s.checked, s.attempted = time.Time{}, time.Time{}
	}
	return s.readLocked()
}

// Current is Status for the handle last passed to it, for the polling endpoints,
// which have no handle of their own. It refreshes a stale value just the same: on
// a quiet site an open tab's polls may be the only reads there are.
func (s *Service) Current() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLocked()
}

// readLocked returns the cached status, or offline once that is past maxAge, and
// starts a background refresh if one is due. s.mu must be held.
func (s *Service) readLocked() Status {
	if s.handle == "" {
		return Status{}
	}
	if !s.refreshing && time.Since(s.attempted) >= s.ttl {
		s.refreshing = true
		s.attempted = time.Now()
		// Deliberately not a request context: that is cancelled the moment the
		// reader's response finishes, long before this refresh could land.
		go s.refresh(s.handle)
	}
	if time.Since(s.checked) > maxAge {
		return Status{}
	}
	return s.cached
}

// refresh probes handle and stores the result. A failure leaves the last good
// result in place to age out on its own, and still counts as an attempt, so an
// outage costs one request per TTL rather than one per page render.
func (s *Service) refresh(handle string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := s.fetch(ctx, handle)
	if err != nil {
		slog.Warn("tiktok live probe failed", "err", err, "handle", handle)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshing = false
	if err != nil || s.handle != handle {
		return // nothing learned, or the result is for an account no longer watched
	}
	s.cached, s.checked = st, time.Now()
}

// liveRoomResponse is the small part of the endpoint's payload that matters. The
// real body is ~7KB, most of it an embedded stream-manifest blob that is present
// whether or not the account is live. The read limit below is generous rather
// than snug for that reason: a truncated body fails to decode, which loses the
// probe.
type liveRoomResponse struct {
	Data struct {
		LiveRoom struct {
			Status int    `json:"status"`
			Title  string `json:"title"`
		} `json:"liveRoom"`
	} `json:"data"`
}

func (s *Service) fetch(ctx context.Context, handle string) (Status, error) {
	u := s.endpoint + "?aid=1988&sourceType=54&uniqueId=" + url.QueryEscape(handle)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Status{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return Status{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Status{}, fmt.Errorf("unexpected status %d from %s", resp.StatusCode, s.endpoint)
	}

	var body liveRoomResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		if errors.Is(err, io.EOF) {
			return Status{}, errors.New("empty response body (TikTok is probably filtering this client)")
		}
		return Status{}, err
	}

	// An unknown handle answers 200 with data:null, which decodes to a zero
	// room - offline, which is the right answer for an account that isn't there.
	room := body.Data.LiveRoom
	if room.Status != liveStatus {
		return Status{}, nil
	}
	return Status{Live: true, Title: room.Title}, nil
}
