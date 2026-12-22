package gitq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/facets-cloud/go-gitq/internal/gittest"
)

// watchFixture is a repo behind a proxy that can fail requests with a status
// and counts the ref listings it served successfully.
type watchFixture struct {
	*fixture
	proxied *Repo
	status  atomic.Int32 // non-zero: answer every request with it
	checks  atomic.Int32
}

func newWatchFixture(t *testing.T, opts ...Option) *watchFixture {
	t.Helper()
	f := &watchFixture{fixture: newFixture(t)}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st := f.status.Load(); st != 0 {
			http.Error(w, "injected", int(st))
			return
		}
		f.srv.Config.Handler.ServeHTTP(w, r)
		if r.Method == "POST" {
			f.checks.Add(1)
		}
	}))
	t.Cleanup(proxy.Close)
	var err error
	if f.proxied, err = Open(context.Background(), proxy.URL+"/proj.git", NewCache(64<<20, true), opts...); err != nil {
		t.Fatal(err)
	}
	return f
}

// start watches in the background; stop cancels it and returns its error.
func (f *watchFixture) start(t *testing.T, branches []string, opts ...WatchOption) (events chan Event, stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	events = make(chan Event, 100)
	done := make(chan error, 1)
	opts = append([]WatchOption{WatchInterval(10 * time.Millisecond)}, opts...)
	before := f.checks.Load()
	go func() {
		done <- f.proxied.Watch(ctx, branches, func(e Event) error { events <- e; return nil }, opts...)
	}()
	t.Cleanup(cancel)
	// Two served checks: the first has been recorded by then.
	waitFor(t, func() bool { return f.checks.Load() >= before+2 })
	return events, func() error { cancel(); return <-done }
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func wantEvent(t *testing.T, events chan Event, want Event) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("event = %+v, want %+v", got, want)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("no event, want %+v", want)
	}
}

func (f *watchFixture) setBranch(t *testing.T, branch, sha string) {
	t.Helper()
	gittest.Git(t, f.bare, "update-ref", "refs/heads/"+branch, sha)
}

func (f *watchFixture) parent(t *testing.T) string {
	return strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", "main~1"))
}

func TestWatchAllBranches(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	events, stop := f.start(t, nil)

	f.setBranch(t, "feature", old)
	wantEvent(t, events, Event{Branch: "feature", NewSHA: old})
	f.setBranch(t, "feature", head)
	wantEvent(t, events, Event{Branch: "feature", OldSHA: old, NewSHA: head})
	gittest.Git(t, f.bare, "update-ref", "-d", "refs/heads/feature")
	wantEvent(t, events, Event{Branch: "feature", OldSHA: head})

	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch = %v, want context.Canceled", err)
	}
	if len(events) != 0 {
		t.Fatalf("extra event %+v", <-events)
	}
}

func TestWatchOnlyNamedBranches(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	events, _ := f.start(t, []string{"refs/heads/main", "later"})

	f.setBranch(t, "main-2", old) // shares main's prefix
	n := f.checks.Load()
	waitFor(t, func() bool { return f.checks.Load() >= n+3 })
	f.setBranch(t, "later", old)
	wantEvent(t, events, Event{Branch: "later", NewSHA: old})
	f.setBranch(t, "main", old) // a force push backwards
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

func TestWatchFrom(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	f.setBranch(t, "new", old)
	f.setBranch(t, "same", old)
	var got []Event
	stop := errors.New("stop")
	err := f.proxied.Watch(context.Background(), nil, func(e Event) error {
		got = append(got, e)
		if len(got) == 3 {
			return stop
		}
		return nil
	}, WatchFrom(map[string]string{"refs/heads/main": strings.ToUpper(old), "gone": old, "same": old, "new": ""}))
	if err != stop {
		t.Fatalf("Watch = %v, want fn's error", err)
	}
	want := []Event{
		{Branch: "gone", OldSHA: old},
		{Branch: "main", OldSHA: old, NewSHA: head},
		{Branch: "new", NewSHA: old},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
}

func TestWatchRetriesThenReports(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	errs := make(chan error, 100)
	events, _ := f.start(t, []string{"main"}, WatchOnError(func(err error) { errs <- err }))

	f.status.Store(http.StatusBadGateway)
	f.setBranch(t, "main", old)
	for range 2 {
		if err := <-errs; !errors.Is(err, ErrServer) {
			t.Fatalf("OnError got %v, want ErrServer", err)
		}
	}
	f.status.Store(0)
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

func TestWatchStopsOnPermanentErrors(t *testing.T) {
	for status, want := range map[int32]error{
		http.StatusUnauthorized: ErrAuth,
		http.StatusNotFound:     ErrNotFound,
	} {
		f := newWatchFixture(t)
		f.status.Store(status)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := f.proxied.Watch(ctx, nil, func(Event) error { return nil })
		cancel()
		if !errors.Is(err, want) {
			t.Errorf("status %d: Watch = %v, want %v", status, err, want)
		}
	}
}

func TestWatchRejectsBadArguments(t *testing.T) {
	f := newWatchFixture(t)
	fn := func(Event) error { return nil }
	if err := f.proxied.Watch(context.Background(), []string{""}, fn); err == nil {
		t.Error("empty branch name accepted")
	}
	if err := f.proxied.Watch(context.Background(), nil, fn, WatchFrom(map[string]string{"main": "main"})); err == nil {
		t.Error("WatchFrom accepted a branch name as a SHA")
	}
}

// With a long RefTTL, a watched branch is still read at its new commit.
func TestWatchRefreshesRefTTL(t *testing.T) {
	ctx := context.Background()
	f := newWatchFixture(t, RefTTL(time.Hour))
	head, old := f.head(t), f.parent(t)
	read := func(want string) {
		t.Helper()
		for _, ref := range []string{"main", "refs/heads/main"} {
			if got, err := f.proxied.GetSHA(ctx, ref); err != nil || got != want {
				t.Fatalf("GetSHA(%s) = %s, %v; want %s", ref, got, err, want)
			}
		}
	}
	read(head)
	f.setBranch(t, "main", old) // moved before the watch: no event will say so
	events, _ := f.start(t, []string{"main"})
	read(old)
	f.setBranch(t, "main", head)
	wantEvent(t, events, Event{Branch: "main", OldSHA: old, NewSHA: head})
	read(head)
}

func TestWatchDelay(t *testing.T) {
	for _, tc := range []struct {
		interval    time.Duration
		failures    int
		rateLimited bool
		want        time.Duration
	}{
		{10 * time.Second, 0, false, 10 * time.Second},
		{10 * time.Second, 1, false, 20 * time.Second},
		{10 * time.Second, 3, false, 80 * time.Second},
		{10 * time.Second, 1000, false, 5 * time.Minute},
		{10 * time.Second, 1, true, time.Minute},
		{10 * time.Second, 4, true, 160 * time.Second},
		{time.Hour, 0, false, time.Hour},
		{time.Hour, 3, true, time.Hour},
	} {
		if got := watchDelay(tc.interval, tc.failures, tc.rateLimited); got != tc.want {
			t.Errorf("watchDelay(%v, %d, %v) = %v, want %v", tc.interval, tc.failures, tc.rateLimited, got, tc.want)
		}
	}
}

func TestWatchTrigger(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, trigger := make(chan Event, 10), make(chan struct{}, 1)
	before := f.checks.Load()
	go func() {
		_ = f.proxied.Watch(ctx, []string{"main"}, func(e Event) error { events <- e; return nil },
			WatchInterval(time.Hour), WatchTrigger(trigger), WatchFrom(map[string]string{"main": head}))
	}()
	waitFor(t, func() bool { return f.checks.Load() > before })

	// The interval never comes round here: only the signals cause checks.
	f.setBranch(t, "main", old)
	trigger <- struct{}{}
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
	f.setBranch(t, "main", head)
	trigger <- struct{}{}
	wantEvent(t, events, Event{Branch: "main", OldSHA: old, NewSHA: head})

	// Closing the channel must not turn into a busy loop.
	close(trigger)
	time.Sleep(50 * time.Millisecond)
	n := f.checks.Load()
	time.Sleep(150 * time.Millisecond)
	if got := f.checks.Load(); got != n {
		t.Errorf("%d checks after the channel was closed", got-n)
	}
}

func TestWatchTriggerWaitsOutRateLimit(t *testing.T) {
	f := newWatchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trigger, errs := make(chan struct{}, 1), make(chan error, 100)
	f.status.Store(http.StatusTooManyRequests)
	go func() {
		_ = f.proxied.Watch(ctx, nil, func(Event) error { return nil },
			WatchInterval(10*time.Millisecond), WatchTrigger(trigger), WatchOnError(func(err error) { errs <- err }))
	}()
	if err := <-errs; !errors.Is(err, ErrRateLimited) {
		t.Fatalf("got %v, want ErrRateLimited", err)
	}
	trigger <- struct{}{}
	select {
	case err := <-errs:
		t.Errorf("a signal caused a check while rate limited: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}
