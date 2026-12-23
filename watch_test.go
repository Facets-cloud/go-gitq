package gitq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func requestBody(r *http.Request) string {
	if r.GetBody == nil {
		return ""
	}
	rc, err := r.GetBody()
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

// lookupHolder holds back the answer to one ref lookup (GetSHA, not Watch's
// listing) after the server has given it.
type lookupHolder struct {
	armed         atomic.Bool
	held, release chan struct{}
}

func newLookupHolder() *lookupHolder {
	return &lookupHolder{held: make(chan struct{}), release: make(chan struct{})}
}

func (h *lookupHolder) option() Option {
	return HTTPClient(&http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil || !strings.Contains(requestBody(r), "refs/tags/") || !h.armed.CompareAndSwap(true, false) {
			return resp, err
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(b))
		close(h.held)
		<-h.release
		return resp, err
	})})
}

// A lookup answered before a branch moved must not be joined, nor cached, once
// the move is known: from an event, the first check, or this Repo's own push.
func TestStaleLookupIsNotReused(t *testing.T) {
	for name, move := range map[string]func(t *testing.T, f *watchFixture, arm func()) (now string){
		"event": func(t *testing.T, f *watchFixture, arm func()) string {
			head, old := f.head(t), f.parent(t)
			events := make(chan Event, 10)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			go f.proxied.Watch(ctx, []string{"main"}, func(e Event) error { events <- e; return nil },
				WatchInterval(10*time.Millisecond), WatchFrom(map[string]string{"main": head}))
			// Past the first check, which forgets every ref.
			n := f.checks.Load()
			waitFor(t, func() bool { return f.checks.Load() >= n+3 })
			arm()
			f.setBranch(t, "main", old)
			wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
			return old
		},
		"first check": func(t *testing.T, f *watchFixture, arm func()) string {
			arm()
			old := f.parent(t)
			f.setBranch(t, "main", old)
			f.start(t, []string{"main"})
			return old
		},
		"save": func(t *testing.T, f *watchFixture, arm func()) string {
			arm()
			sha, err := f.proxied.Save(context.Background(), "main", f.head(t), "m", Author{Name: "a", Email: "a@b"},
				map[string][]byte{"new.txt": []byte("x")})
			if err != nil {
				t.Fatal(err)
			}
			return sha
		},
	} {
		for _, ref := range []string{"main", "refs/heads/main", "HEAD"} {
			t.Run(name+"/"+ref, func(t *testing.T) {
				h := newLookupHolder()
				f := newWatchFixture(t, RefTTL(time.Hour), h.option())
				lookup := make(chan error, 1)
				arm := func() {
					h.armed.Store(true)
					go func() {
						_, err := f.proxied.GetSHA(context.Background(), ref)
						lookup <- err
					}()
					<-h.held
				}
				now := move(t, f, arm)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if got, err := f.proxied.GetSHA(ctx, ref); err != nil || got != now {
					t.Errorf("during the old lookup: GetSHA = %s, %v; want %s", got, err, now)
				}
				close(h.release)
				if err := <-lookup; err != nil {
					t.Fatal(err)
				}
				if got, err := f.proxied.GetSHA(context.Background(), ref); err != nil || got != now {
					t.Errorf("after the old lookup: GetSHA = %s, %v; want %s", got, err, now)
				}
			})
		}
	}
}

// With RefTTL, a Save is seen at once under every name of its branch.
func TestSaveForgetsEveryNameOfTheBranch(t *testing.T) {
	f := newWatchFixture(t, RefTTL(time.Hour))
	ctx := context.Background()
	refs := []string{"main", "refs/heads/main", "HEAD"}
	for _, ref := range refs {
		if _, err := f.proxied.GetSHA(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	now, err := f.proxied.Save(ctx, "main", f.head(t), "m", Author{Name: "a", Email: "a@b"},
		map[string][]byte{"new.txt": []byte("x")})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		if got, err := f.proxied.GetSHA(ctx, ref); err != nil || got != now {
			t.Errorf("GetSHA(%q) = %s, %v; want %s", ref, got, err, now)
		}
	}
}

// Pushing one branch does not keep a lookup of another from being cached.
func TestPushKeepsLookupsOfOtherBranches(t *testing.T) {
	h := newLookupHolder()
	f := newWatchFixture(t, RefTTL(time.Hour), h.option())
	ctx := context.Background()
	head, old := f.head(t), f.parent(t)
	h.armed.Store(true)
	lookup := make(chan error, 1)
	go func() {
		_, err := f.proxied.GetSHA(ctx, "main")
		lookup <- err
	}()
	<-h.held
	if err := f.proxied.CreateBranch(ctx, "other", head); err != nil {
		t.Fatal(err)
	}
	close(h.release)
	if err := <-lookup; err != nil {
		t.Fatal(err)
	}
	f.setBranch(t, "main", old) // by someone else: only a new request would see it
	if got, err := f.proxied.GetSHA(ctx, "main"); err != nil || got != head {
		t.Errorf("GetSHA = %s, %v; want the cached %s", got, err, head)
	}
	if n := len(f.proxied.r.lookups); n != 0 {
		t.Errorf("%d finished lookups still tracked", n)
	}
}

// Signals while the server fails neither hammer it nor run up the backoff.
func TestWatchTriggerDuringFailures(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	const interval = 50 * time.Millisecond
	trigger, errs := make(chan struct{}, 1), make(chan error, 100)
	failed := 0
	events, _ := f.start(t, []string{"main"}, WatchInterval(interval), WatchTrigger(trigger),
		WatchOnError(func(err error) {
			if failed++; failed <= 12 { // none pending after the last one
				trigger <- struct{}{}
			}
			errs <- err
		}))
	f.status.Store(http.StatusBadGateway)
	<-errs
	begin := time.Now()
	for range 12 {
		<-errs
	}
	if took := time.Since(begin); took < 11*interval {
		t.Errorf("12 checks in %v, want one per %v", took, interval)
	}
	f.setBranch(t, "main", old)
	f.status.Store(0)
	// 13 counted failures would mean waiting 5 minutes.
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

// A signal held back after a failed check causes a check before the backoff ends.
func TestWatchHeldSignalIsNotLost(t *testing.T) {
	f := newWatchFixture(t)
	trigger, errs := make(chan struct{}, 1), make(chan error, 100)
	f.start(t, nil, WatchInterval(40*time.Millisecond), WatchTrigger(trigger), WatchOnError(func(err error) { errs <- err }))
	f.status.Store(http.StatusBadGateway)
	for range 6 {
		<-errs
	}
	trigger <- struct{}{} // the next regular check is 2.56s away
	begin := time.Now()
	<-errs
	if took := time.Since(begin); took > 2*time.Second {
		t.Errorf("the signal caused a check only after %v", took)
	}
}

func TestWatchHold(t *testing.T) {
	for _, tc := range []struct {
		interval    time.Duration
		failures    int
		rateLimited bool
		want        time.Duration
	}{
		{time.Second, 5, false, time.Second},
		{10 * time.Second, 1, true, time.Minute},
		{10 * time.Second, 4, true, 160 * time.Second},
		{10 * time.Second, 1000, true, 5 * time.Minute},
		// Signals must get through however long the interval is.
		{maxWatchInterval, 1, false, 10 * time.Second},
		{maxWatchInterval, 1, true, time.Minute},
	} {
		if got := watchHold(tc.interval, tc.failures, tc.rateLimited); got != tc.want {
			t.Errorf("watchHold(%v, %d, %v) = %v, want %v", tc.interval, tc.failures, tc.rateLimited, got, tc.want)
		}
	}
}

func TestWatchJitter(t *testing.T) {
	for _, tc := range []struct{ interval, d, min, max time.Duration }{
		{10 * time.Second, 10 * time.Second, 10 * time.Second, 11 * time.Second},
		{10 * time.Second, 5 * time.Minute, 270 * time.Second, 5 * time.Minute},
		{290 * time.Second, 290 * time.Second, 290 * time.Second, 5 * time.Minute},
		{5 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute},
		{time.Hour, time.Hour, time.Hour, 66 * time.Minute},
		{maxWatchInterval, maxWatchInterval, maxWatchInterval, math.MaxInt64},
	} {
		for range 1000 {
			if got := watchJitter(tc.interval, tc.d); got < tc.min || got > tc.max {
				t.Fatalf("watchJitter(%v, %v) = %v, want %v to %v", tc.interval, tc.d, got, tc.min, tc.max)
			}
		}
	}
}

func TestWatchRetriesAuthFuncErrors(t *testing.T) {
	mintErr := errors.New("connection reset")
	var failing atomic.Bool
	f := newWatchFixture(t, AuthFunc(func(*http.Request) error {
		if failing.Load() {
			return mintErr
		}
		return nil
	}))
	head, old := f.head(t), f.parent(t)
	errs := make(chan error, 100)
	events, _ := f.start(t, []string{"main"}, WatchOnError(func(err error) { errs <- err }))
	failing.Store(true)
	select {
	case err := <-errs:
		if !errors.Is(err, mintErr) || !errors.Is(err, ErrAuth) {
			t.Errorf("OnError got %v, want ErrAuth and AuthFunc's error", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("AuthFunc's error was not reported")
	}
	if _, err := f.proxied.GetSHA(context.Background(), "main"); !errors.Is(err, ErrAuth) || !errors.Is(err, mintErr) {
		t.Errorf("GetSHA = %v, want ErrAuth and AuthFunc's error", err)
	}
	f.setBranch(t, "main", old)
	failing.Store(false)
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

func TestWatchSignalsOnly(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, trigger := make(chan Event, 10), make(chan struct{}, 1)
	before := f.checks.Load()
	go f.proxied.Watch(ctx, []string{"main"}, func(e Event) error { events <- e; return nil },
		WatchInterval(math.MaxInt64), WatchTrigger(trigger), WatchFrom(map[string]string{"main": head}))
	waitFor(t, func() bool { return f.checks.Load() > before })
	time.Sleep(300 * time.Millisecond)
	if n := f.checks.Load() - before; n != 1 {
		t.Fatalf("%d checks without a signal, want 1", n)
	}
	f.setBranch(t, "main", old)
	trigger <- struct{}{}
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

func TestWatchFromZeroSHA(t *testing.T) {
	f := newWatchFixture(t)
	zero := strings.Repeat("0", 40)
	events, _ := f.start(t, nil, WatchFrom(map[string]string{"main": zero, "never": zero}))
	wantEvent(t, events, Event{Branch: "main", NewSHA: f.head(t)})
	if len(events) != 0 {
		t.Errorf("extra event %+v", <-events)
	}
}

func TestWatchChecksNames(t *testing.T) {
	f := newWatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := f.proxied.Watch(ctx, []string{"main\n"}, func(Event) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "invalid branch name") {
		t.Errorf("Watch = %v, want an invalid branch name", err)
	}

	// Only watched branches need a valid SHA.
	stop := errors.New("stop")
	err = f.proxied.Watch(ctx, []string{"main"}, func(Event) error { return stop },
		WatchFrom(map[string]string{"main": f.parent(t), "other": "not a SHA"}))
	if err != stop {
		t.Errorf("Watch = %v, want fn's error", err)
	}
}

// Signals waiting when a check starts are one check; ones sent during it are one more.
func TestWatchTriggerBurst(t *testing.T) {
	trigger := make(chan struct{}, 50)
	burst := func() {
		for range cap(trigger) {
			select {
			case trigger <- struct{}{}:
			default:
			}
		}
	}
	var during atomic.Bool
	f := newWatchFixture(t, HTTPClient(&http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if during.CompareAndSwap(true, false) {
			burst()
		}
		return http.DefaultTransport.RoundTrip(r)
	})}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	burst()
	during.Store(true)
	before := f.checks.Load()
	go f.proxied.Watch(ctx, nil, func(Event) error { return nil }, WatchInterval(time.Hour), WatchTrigger(trigger))
	waitFor(t, func() bool { return f.checks.Load() >= before+2 })
	time.Sleep(300 * time.Millisecond)
	if n := f.checks.Load() - before; n != 2 {
		t.Errorf("%d checks, want 2", n)
	}
}

// When fn fails or cancels, the rest of the batch is not delivered, and a watch
// from what was handled reports it.
func TestWatchStopsMidBatch(t *testing.T) {
	f := newWatchFixture(t)
	head := f.head(t)
	f.setBranch(t, "b", head)
	f.setBranch(t, "c", head)
	stop := errors.New("stop")
	for name, end := range map[string]struct {
		fn   func(cancel func()) error
		want error
	}{
		"error":  {func(func()) error { return stop }, stop},
		"cancel": {func(cancel func()) error { cancel(); return nil }, context.Canceled},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		saved := map[string]string{"main": head}
		var got []Event
		err := f.proxied.Watch(ctx, nil, func(e Event) error {
			got = append(got, e)
			saved[e.Branch] = e.NewSHA
			return end.fn(cancel)
		}, WatchFrom(saved))
		cancel()
		if want := []Event{{Branch: "b", NewSHA: head}}; !errors.Is(err, end.want) || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Watch = %v with events %+v, want %v with %+v", name, err, got, end.want, want)
		}
		err = f.proxied.Watch(context.Background(), nil, func(e Event) error {
			if want := (Event{Branch: "c", NewSHA: head}); e != want {
				t.Errorf("%s: resumed with %+v, want %+v", name, e, want)
			}
			return stop
		}, WatchFrom(saved))
		if err != stop {
			t.Errorf("%s: resumed Watch = %v", name, err)
		}
	}
}

func TestWatchStopsWhenTooLarge(t *testing.T) {
	f := newWatchFixture(t, MaxRefsSize(4<<10))
	for i := range 80 {
		f.setBranch(t, fmt.Sprintf("branch-%03d", i), f.head(t))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.proxied.Watch(ctx, nil, func(Event) error { return nil }); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Watch = %v, want ErrTooLarge", err)
	}
}

// watchRetry shortens the 10 seconds after which an owed check is retried.
func watchRetry(d time.Duration) WatchOption { return func(c *watchConfig) { c.retry = d } }

// With a long interval, a signal whose check failed is not forgotten.
func TestWatchRetriesSignalledCheck(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, trigger, errs := make(chan Event, 10), make(chan struct{}, 1), make(chan error, 100)
	before := f.checks.Load()
	go f.proxied.Watch(ctx, []string{"main"}, func(e Event) error { events <- e; return nil },
		WatchInterval(time.Hour), watchRetry(10*time.Millisecond), WatchTrigger(trigger),
		WatchOnError(func(err error) { errs <- err }))
	waitFor(t, func() bool { return f.checks.Load() > before })

	f.status.Store(http.StatusBadGateway)
	f.setBranch(t, "main", old)
	trigger <- struct{}{}
	<-errs
	f.status.Store(0)
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

// With a long interval, a failed first check is retried, so that the first
// signal reports a change instead of setting the starting state.
func TestWatchRetriesFirstCheck(t *testing.T) {
	f := newWatchFixture(t)
	head, old := f.head(t), f.parent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, trigger, errs := make(chan Event, 10), make(chan struct{}, 1), make(chan error, 100)
	before := f.checks.Load()
	f.status.Store(http.StatusBadGateway)
	go f.proxied.Watch(ctx, []string{"main"}, func(e Event) error { events <- e; return nil },
		WatchInterval(time.Hour), watchRetry(10*time.Millisecond), WatchTrigger(trigger),
		WatchOnError(func(err error) { errs <- err }))
	<-errs
	f.status.Store(0)
	waitFor(t, func() bool { return f.checks.Load() > before })
	f.setBranch(t, "main", old)
	trigger <- struct{}{}
	wantEvent(t, events, Event{Branch: "main", OldSHA: head, NewSHA: old})
}

// A failed regular check waits for the interval, as nobody asked for it.
func TestWatchRegularCheckKeepsInterval(t *testing.T) {
	f := newWatchFixture(t)
	const interval = 200 * time.Millisecond
	failed := make(chan time.Time, 100)
	f.start(t, nil, WatchInterval(interval), watchRetry(time.Millisecond),
		WatchOnError(func(error) { failed <- time.Now() }))
	f.status.Store(http.StatusBadGateway)
	first := <-failed
	if gap := (<-failed).Sub(first); gap < interval {
		t.Errorf("retried after %v, want at least %v", gap, interval)
	}
}
