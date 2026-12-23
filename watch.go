package gitq

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/facets-cloud/go-gitq/internal/object"
	"github.com/facets-cloud/go-gitq/internal/wire"
)

const (
	defaultWatchInterval = 10 * time.Second
	maxWatchInterval     = time.Duration(math.MaxInt64 / 2) // leaves room for the jitter
	maxWatchBackoff      = 5 * time.Minute
	rateLimitBackoff     = time.Minute     // least wait after ErrRateLimited
	watchCheckTimeout    = 2 * time.Minute // a hung connection must not end the watch
)

// Event is a branch that was created, moved or deleted.
type Event struct {
	Branch string // without "refs/heads/"
	OldSHA string // "" if the branch was created
	NewSHA string // "" if the branch was deleted
}

// WatchOption configures Watch.
type WatchOption func(*watchConfig)

type watchConfig struct {
	interval time.Duration
	from     map[string]string
	hasFrom  bool
	onError  func(error)
	trigger  <-chan struct{}
	retry    time.Duration // longest first wait for an owed check; tests shorten it
}

// WatchInterval sets the time between regular checks. Default 10 seconds.
// After a failure the wait grows (see Watch). With an interval over 10 seconds,
// the first check and the checks that signals cause (see WatchTrigger) are
// retried sooner than that: usually after 10 to 20 seconds, then with growing
// waits of up to 5 minutes. With math.MaxInt64 there are only those checks and
// their retries.
func WatchInterval(d time.Duration) WatchOption { return func(c *watchConfig) { c.interval = d } }

// WatchFrom starts from the commits the caller last saw (branch name to SHA)
// instead of the branches' current state, so changes made while nothing was
// watching are reported by the first check. A watched branch missing from
// shas, or mapped to "" or the all-zero SHA, counts as not existing yet and is
// reported as created. Entries for branches that are not watched are ignored.
//
// To resume after a restart, pass WatchFrom from the first run on, with an
// empty map then: it reports every branch once. Save every Event, deletions
// (NewSHA "") included, and pass what was saved. Without WatchFrom on the first
// run, a branch that never moved is never reported, so it is missing from what
// was saved and the next run reports it as created.
func WatchFrom(shas map[string]string) WatchOption {
	from := make(map[string]string, len(shas))
	for b, sha := range shas {
		if sha != "" && sha != object.ZeroHash.String() {
			from[strings.TrimPrefix(b, "refs/heads/")] = strings.ToLower(sha)
		}
	}
	return func(c *watchConfig) { c.from, c.hasFrom = from, true }
}

// WatchOnError sets a function called with each error Watch is about to retry.
// Without it those errors are silent, including ones that waiting may not fix.
func WatchOnError(fn func(error)) WatchOption { return func(c *watchConfig) { c.onError = fn } }

// WatchTrigger makes Watch check at once each time it receives from ch, on top
// of its regular checks. Use it when something else can tell that the
// repository changed: a webhook, a message queue, the program that pushed.
//
// Signal after the push, without blocking, on a channel with a buffer of one:
//
//	select {
//	case ch <- struct{}{}:
//	default: // a check is already due
//	}
//
// A signal sent during a check causes one more check, so no change is missed;
// signals waiting in ch when a check starts are covered by that check. After a
// failed check, signals wait for one WatchInterval (at most 10 seconds), and
// while the server is rate limiting for 1 to 5 minutes; they then cause a
// check. If the check a signal caused fails, it is retried without another
// signal. Closing ch leaves only the regular checks.
func WatchTrigger(ch <-chan struct{}) WatchOption { return func(c *watchConfig) { c.trigger = ch } }

func (r *repo) watch(ctx context.Context, branches []string, fn func(Event) error, opts []WatchOption) error {
	cfg := watchConfig{interval: defaultWatchInterval, retry: defaultWatchInterval}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.interval <= 0 {
		cfg.interval = defaultWatchInterval
	}
	cfg.interval = min(cfg.interval, maxWatchInterval)
	names := make(map[string]bool, len(branches)) // empty = every branch
	for _, b := range branches {
		b, err := branchName(b)
		if err != nil {
			return err
		}
		names[b] = true
	}

	var seen map[string]string // nil until there is something to compare with
	if cfg.hasFrom {
		seen = make(map[string]string, len(cfg.from))
		for b, sha := range cfg.from {
			if len(names) > 0 && !names[b] {
				continue
			}
			if !isHexSHA(sha) {
				return fmt.Errorf("gitq: WatchFrom: %q is not a commit SHA", sha)
			}
			seen[b] = sha
		}
	}

	failures := 0
	first := true
	signalled := false // a signal, not the timer, caused this check
	owed := true       // the first check, or a signal's, has not succeeded yet
	for {
		// This check covers the signals already sent. Not until empty: a
		// sender in a loop could keep it from ever checking.
		for range len(cfg.trigger) {
			select {
			case <-cfg.trigger:
				owed = true
			default: // another receiver took it
			}
		}
		now, err := r.branchSHAs(ctx, names)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err == nil:
			failures, owed = 0, false
			if first {
				// RefTTL may hold refs resolved before the watch began.
				r.forgetAllRefs()
				first = false
			}
			events := diffBranches(seen, now)
			if seen == nil {
				events = nil // the starting state is not a change
			}
			for _, e := range events {
				r.forgetRef(e.Branch)
				r.forgetRef("refs/heads/" + e.Branch)
			}
			for _, e := range events {
				if err := fn(e); err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			seen = now
		case !errors.Is(err, wire.ErrAuthFunc) && // a token service can recover
			(errors.Is(err, ErrAuth) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrTooLarge)):
			return err // waiting does not fix these
		default:
			if !signalled { // else a burst of signals would run up the backoff
				failures++
			}
			if cfg.onError != nil {
				cfg.onError(err)
			}
		}

		limited := errors.Is(err, ErrRateLimited)
		base := cfg.interval
		if owed { // a long interval must not delay what someone is waiting for
			base = min(base, cfg.retry)
		}
		t := time.NewTimer(watchJitter(base, watchDelay(base, failures, limited)))
		trigger := cfg.trigger
		var release <-chan time.Time
		if err != nil {
			trigger, release = nil, time.After(watchHold(cfg.interval, failures, limited))
		}
		signalled = false
		for wait := true; wait; {
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
				wait = false
			case <-release:
				trigger = cfg.trigger
			case _, ok := <-trigger:
				if ok {
					signalled, owed, wait = true, true, false
				} else {
					cfg.trigger, trigger = nil, nil // closed: it would fire forever
				}
			}
		}
		t.Stop()
	}
}

// watchDelay is the wait before the next check: interval, doubled for each
// failure in a row up to maxWatchBackoff, and never less than interval.
func watchDelay(interval time.Duration, failures int, rateLimited bool) time.Duration {
	d := interval
	for i := 0; i < failures && d < maxWatchBackoff; i++ {
		d *= 2
	}
	if rateLimited {
		d = max(d, rateLimitBackoff)
	}
	return max(interval, min(d, maxWatchBackoff))
}

// watchJitter is d plus up to 10%, so that many watchers do not check in step.
// It is never less than interval, nor more than maxWatchBackoff unless
// interval itself is.
func watchJitter(interval, d time.Duration) time.Duration {
	lo, hi := d, d+d/10
	if interval <= maxWatchBackoff && hi > maxWatchBackoff {
		hi = maxWatchBackoff
		lo = max(interval, hi-hi/10)
	}
	return lo + rand.N(hi-lo+1)
}

// watchHold is how long signals wait after a failed check. It does not grow
// with a long interval: a watch that relies on signals must get to use them.
func watchHold(interval time.Duration, failures int, rateLimited bool) time.Duration {
	d := min(interval, defaultWatchInterval)
	if rateLimited {
		d = watchDelay(d, failures, true)
	}
	return d
}

// branchSHAs returns the current commit of each branch in names (empty = all)
// that exists, in one request.
func (r *repo) branchSHAs(ctx context.Context, names map[string]bool) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, watchCheckTimeout)
	defer cancel()
	prefixes := []string{"refs/heads/"}
	if len(names) > 0 {
		prefixes = prefixes[:0]
		for b := range names {
			prefixes = append(prefixes, "refs/heads/"+b)
		}
	}
	refs, err := r.wc.LsRefs(ctx, prefixes)
	if err != nil {
		return nil, mapErr(err)
	}
	out := make(map[string]string, len(refs))
	for _, rf := range refs {
		// The server matches prefixes: "main" also lists "main-2".
		if b, ok := strings.CutPrefix(rf.Name, "refs/heads/"); ok && (len(names) == 0 || names[b]) {
			out[b] = rf.Hash.String()
		}
	}
	return out, nil
}

// diffBranches returns what changed from old to now, sorted by branch.
func diffBranches(old, now map[string]string) []Event {
	var events []Event
	for b, sha := range now {
		if old[b] != sha {
			events = append(events, Event{Branch: b, OldSHA: old[b], NewSHA: sha})
		}
	}
	for b, sha := range old {
		if _, ok := now[b]; !ok {
			events = append(events, Event{Branch: b, OldSHA: sha})
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Branch < events[j].Branch })
	return events
}
