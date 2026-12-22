package gitq

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

const (
	defaultWatchInterval = 10 * time.Second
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
}

// WatchInterval sets the time between checks. Default 10 seconds.
func WatchInterval(d time.Duration) WatchOption { return func(c *watchConfig) { c.interval = d } }

// WatchFrom starts from the commits the caller last saw (branch name to SHA)
// instead of the branches' current state, so changes made while nothing was
// watching are reported by the first check. A watched branch missing from
// shas, or mapped to "", counts as not existing yet and is reported as created.
func WatchFrom(shas map[string]string) WatchOption {
	from := make(map[string]string, len(shas))
	for b, sha := range shas {
		if sha != "" {
			from[strings.TrimPrefix(b, "refs/heads/")] = strings.ToLower(sha)
		}
	}
	return func(c *watchConfig) { c.from, c.hasFrom = from, true }
}

// WatchOnError sets a function called with each error Watch is about to retry.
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
// A signal sent during a check causes one more check, so no change is missed.
// Signals are held back while the server is rate limiting. Closing ch leaves
// only the regular checks.
func WatchTrigger(ch <-chan struct{}) WatchOption { return func(c *watchConfig) { c.trigger = ch } }

func (r *repo) watch(ctx context.Context, branches []string, fn func(Event) error, opts []WatchOption) error {
	cfg := watchConfig{interval: defaultWatchInterval}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.interval <= 0 {
		cfg.interval = defaultWatchInterval
	}
	names := make(map[string]bool, len(branches)) // empty = every branch
	for _, b := range branches {
		b = strings.TrimPrefix(b, "refs/heads/")
		if b == "" {
			return errors.New("gitq: empty branch name")
		}
		names[b] = true
	}

	var seen map[string]string // nil until there is something to compare with
	if cfg.hasFrom {
		seen = make(map[string]string, len(cfg.from))
		for b, sha := range cfg.from {
			if !isHexSHA(sha) {
				return fmt.Errorf("gitq: WatchFrom: %q is not a commit SHA", sha)
			}
			if len(names) == 0 || names[b] {
				seen[b] = sha
			}
		}
	}

	failures := 0
	first := true
	for {
		now, err := r.branchSHAs(ctx, names)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err == nil:
			failures = 0
			if first {
				// RefTTL may hold refs resolved before the watch began.
				r.refMu.Lock()
				clear(r.refs)
				r.refMu.Unlock()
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
		case errors.Is(err, ErrAuth), errors.Is(err, ErrNotFound), errors.Is(err, ErrTooLarge):
			return err // waiting does not fix these
		default:
			failures++
			if cfg.onError != nil {
				cfg.onError(err)
			}
		}

		// Up to 10% extra, so that many watchers do not check in step.
		limited := errors.Is(err, ErrRateLimited)
		d := watchDelay(cfg.interval, failures, limited)
		t := time.NewTimer(d + rand.N(d/10+1))
		trigger := cfg.trigger
		if limited {
			trigger = nil
		}
		for wait := true; wait; {
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
				wait = false
			case _, ok := <-trigger:
				if wait = !ok; !ok {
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
