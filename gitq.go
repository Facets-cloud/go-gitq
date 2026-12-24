// Package gitq reads and writes remote git repositories without a clone or
// checkout. It talks the git smart-HTTP protocol (v2) directly: file contents,
// listings and history are fetched on demand and cached in memory.
//
//	cache := gitq.NewCache(256<<20, true) // one per process
//	repo, _ := gitq.Open(ctx, "https://github.com/hashicorp/terraform", cache)
//	data, _ := repo.GetContent(ctx, "main", "README.md")
//
// A ref is anywhere a branch name, tag name or full commit SHA.
package gitq

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

var (
	// ErrNotFound: the ref, commit, file or directory does not exist.
	ErrNotFound = errors.New("gitq: not found")
	// ErrConflict: Save's branch is no longer at the expected SHA.
	ErrConflict = errors.New("gitq: branch moved")
	// ErrUnsupported: the server lacks protocol v2 or partial-clone filters.
	ErrUnsupported = errors.New("gitq: server does not support protocol v2 with filters")
	// ErrAuth: credentials missing or rejected.
	ErrAuth = errors.New("gitq: authentication failed")
	// ErrTooLarge: the server sent more than MaxFileSize, MaxFetchSize or
	// MaxRefsSize allow.
	ErrTooLarge = errors.New("gitq: response exceeds size limit")
	// ErrRateLimited: the server is rate limiting (429, or 403 with rate-limit headers).
	ErrRateLimited = errors.New("gitq: rate limited")
	// ErrServer: the server failed (HTTP 5xx); the status is in the message.
	ErrServer = errors.New("gitq: server error")
)

// File is one file in a listing.
type File struct {
	Path string // relative to the repo root
	SHA  string // blob id; changes only when the content changes
	Mode uint32 // git mode: 0o100644, 0o100755, 0o120000 (symlink)
}

// Commit is one entry of a history.
type Commit struct {
	SHA     string
	Parents []string // parent SHAs, first parent first; none for a root commit
	Author  string
	Email   string
	Date    time.Time
	Message string
}

// Change is one file changed between two refs.
type Change struct {
	Status string // "A" added, "M" modified, "D" deleted
	Path   string
}

// Author identifies who a Save is attributed to. It is written into the
// commit as given. Save, SaveForce and BuildCommit return an error if Name or
// Email contains '<', '>', '\n' or '\r', which would break the commit's
// author line. They do not clean names up as JGit's PersonIdent does (trim
// leading and trailing whitespace and control characters, then drop '<', '>'
// and '\n'); a caller that must match JGit applies that cleanup first.
type Author struct {
	Name  string
	Email string
}

// SaveOption configures Save and SaveForce. With none, Save behaves as it
// always has. Together, SaveExactMessage, SaveTime and SaveCommitUnchanged make
// the commit a pure function of its inputs (tree, parent, author, time,
// message), so a caller can reproduce, byte for byte and so commit id for
// commit id, the commit another git writer (such as JGit's CommitBuilder) makes
// for the same change.
type SaveOption func(*saveConfig)

type saveConfig struct {
	exactMessage    bool
	when            time.Time
	commitUnchanged bool
}

// SaveExactMessage commits the message exactly as given. Without it, Save
// appends a "\n" to a non-empty message that does not end in one, as git
// commit does; JGit does not.
func SaveExactMessage() SaveOption { return func(c *saveConfig) { c.exactMessage = true } }

// SaveTime makes t the author and committer time of the commit, instead of
// the time of the call. The commit records t's Unix seconds (sub-second
// precision is dropped) and the UTC offset of t's Location at t, as ±hhmm:
// time.Date(..., kolkata) gives +0530, a time.FixedZone of -8h gives -0800.
// A zero t means the time of the call.
func SaveTime(t time.Time) SaveOption { return func(c *saveConfig) { c.when = t } }

// SaveCommitUnchanged commits whenever files writes at least one path (a
// non-nil value), even if every written path already has that content and the
// tree is unchanged: the new commit has its parent's tree. This is what JGit
// does when it rewrites identical content.
//
// When no path is written — files is empty, or holds only deletes of paths
// that do not exist — Save still commits and pushes nothing and returns
// expectedSHA (ErrConflict if the branch moved), as without this option; JGit
// makes no commit then either. A delete of a file that exists changes the tree
// and always commits.
//
// A nil value for a path that is a directory deletes nothing with this option:
// like JGit, which only deletes paths its index holds (files), it is the delete
// of a missing path, so on its own it makes no commit. Without the option a nil
// directory path deletes the whole directory, as Save always has.
//
// SaveForce always commits; there the option only keeps directories.
func SaveCommitUnchanged() SaveOption { return func(c *saveConfig) { c.commitUnchanged = true } }

// Option configures Open.
type Option func(*config)

type config struct {
	httpClient   *http.Client
	auth         func(*http.Request) error
	refTTL       time.Duration
	historyDepth int
	maxFile      int64
	maxFetch     int64
	maxRefs      int64
}

const (
	defaultMaxFile  = 100 << 20 // GitHub's own hard limit per file
	defaultMaxFetch = 512 << 20
	defaultMaxRefs  = 16 << 20 // ~2x the ls-refs answer of a repository with 100k refs
)

// Token authenticates with an access token over HTTP basic auth, using the
// username each host expects alongside a token: "x-token-auth" on bitbucket.org
// (repository/workspace access tokens), "x-access-token" on github.com and
// GitHub Enterprise Cloud (*.ghe.com), and "oauth2" elsewhere, which GitLab
// (gitlab.com and self-hosted), Gitea and GitHub Enterprise Server accept.
// Use BasicAuth to choose the username yourself (e.g. Bitbucket app passwords).
func Token(token string) Option {
	return func(c *config) {
		c.auth = func(r *http.Request) error {
			r.SetBasicAuth(tokenUser(r.URL.Hostname()), token)
			return nil
		}
	}
}

func tokenUser(host string) string {
	host = strings.ToLower(host)
	switch {
	case host == "bitbucket.org":
		return "x-token-auth"
	case host == "github.com" || strings.HasSuffix(host, ".ghe.com"):
		return "x-access-token"
	default:
		return "oauth2"
	}
}

// BasicAuth authenticates with a username and password or app password.
func BasicAuth(user, password string) Option {
	return func(c *config) {
		c.auth = func(r *http.Request) error {
			r.SetBasicAuth(user, password)
			return nil
		}
	}
}

// AuthFunc sets a function called on every request to add credentials, for
// tokens that rotate (GitHub App installation tokens, OAuth refresh): set the
// Authorization header from the current token, e.g. with
// req.SetBasicAuth("x-access-token", tok). req.Context() is the caller's
// context. An error aborts the request and the call fails with ErrAuth, except
// that Watch retries.
func AuthFunc(fn func(req *http.Request) error) Option {
	return func(c *config) { c.auth = fn }
}

// MaxFileSize sets the largest file, tree or commit accepted from the server;
// a larger one fails the call instead of being allocated. Default 100 MiB.
func MaxFileSize(n int64) Option { return func(c *config) { c.maxFile = n } }

// MaxFetchSize caps one fetch from the server: both the bytes received and the
// memory its objects decode into (their sizes plus 256 bytes each). A larger
// response fails the call with ErrTooLarge. Default 512 MiB. Up to 4 fetches
// run at once per call.
func MaxFetchSize(n int64) Option { return func(c *config) { c.maxFetch = n } }

// MaxRefsSize caps the bytes read from each response that lists refs or
// capabilities: the capability advertisement Open reads, every ls-refs answer
// (GetSHA, ListBranches and each branch or tag lookup), and Save's receive-pack
// advertisement and push report. A larger response fails the call with
// ErrTooLarge, and gitq stops reading at the cap. Default 16 MiB: a repository
// with 100k refs answers in 8-10 MiB, a capability advertisement is under
// 1 KiB, and a branch or tag lookup lists only the refs it matches, so only a
// broken or hostile server gets near it. A response at the cap can briefly
// take about 4x its size in heap (up to ~14x for a hostile stream of minimal
// lines), so set it lower under a tight memory limit. n <= 0 removes the cap.
func MaxRefsSize(n int64) Option { return func(c *config) { c.maxRefs = n } }

// HTTPClient sets the http.Client used for every request.
func HTTPClient(h *http.Client) Option { return func(c *config) { c.httpClient = h } }

// RefTTL sets how long a resolved branch or tag is reused before asking the
// server again. Default 0: always ask. Commit SHAs never expire.
func RefTTL(d time.Duration) Option { return func(c *config) { c.refTTL = d } }

// HistoryDepth sets how many commits GetHistory and GetChanges fetch per call
// when the history is not cached yet. Default 100.
func HistoryDepth(n int) Option { return func(c *config) { c.historyDepth = n } }

// Cache holds everything fetched from servers (file contents, directory
// listings, commits) in memory up to a fixed budget; least recently used
// objects are evicted first, and are fetched again if needed. Objects are keyed
// by their git hash, so one Cache can and should be shared by every Repo in the
// process: the budget is then process-wide and identical files are stored once.
//
// A Repo keeps nothing outside its Cache except resolved refs (when RefTTL is
// set), so the budget bounds memory at rest. Size it to hold at least the
// directory listings of your largest repo at one commit (a few MB for
// hashicorp/terraform), or reads will refetch them.
type Cache struct{ objs *objLRU }

// NewCache returns a cache that uses at most maxBytes of memory; maxBytes 0
// caches nothing. With compress, file contents are stored compressed (source
// code typically shrinks 3-5x, so the budget holds that many more files) and
// each hit pays a decompression (roughly 20us per 10KB). Without it, hits are
// near-free but the budget holds fewer files.
func NewCache(maxBytes int64, compress bool) *Cache {
	return &Cache{objs: newObjLRU(maxBytes, compress)}
}

// CacheStats describes what a Cache holds.
type CacheStats struct {
	Files       int   // cached file contents
	Trees       int   // cached directory listings
	Commits     int   // cached commits
	StoredBytes int64 // memory used by all of them (files compressed, if enabled)
	FileBytes   int64 // uncompressed size of the cached file contents
}

// Stats reports the current cache contents.
func (c *Cache) Stats() CacheStats { return c.objs.stats() }

// Repo is a handle to one remote repository. It is safe for concurrent use.
type Repo struct {
	r *repo
}

// Open connects to a repository. url may be https://host/owner/repo(.git) or
// an scp/ssh style git@host:owner/repo.git, which is rewritten to HTTPS.
// It checks the server supports protocol v2 with filters.
func Open(ctx context.Context, url string, cache *Cache, opts ...Option) (*Repo, error) {
	if cache == nil {
		return nil, errors.New("gitq: Open needs a cache; create one with gitq.NewCache and share it")
	}
	cfg := config{historyDepth: 100, maxFile: defaultMaxFile, maxFetch: defaultMaxFetch, maxRefs: defaultMaxRefs}
	for _, o := range opts {
		o(&cfg)
	}
	r, err := open(ctx, url, cfg, cache.objs)
	if err != nil {
		return nil, err
	}
	return &Repo{r: r}, nil
}

// GetSHA resolves a branch, tag or SHA to a commit SHA.
func (r *Repo) GetSHA(ctx context.Context, ref string) (string, error) {
	return r.r.getSHA(ctx, ref)
}

// ListBranches returns branch names (without "refs/heads/").
func (r *Repo) ListBranches(ctx context.Context) ([]string, error) {
	return r.r.listBranches(ctx)
}

// GetContent returns one file's content at ref.
func (r *Repo) GetContent(ctx context.Context, ref, path string) ([]byte, error) {
	return r.r.getContent(ctx, ref, path)
}

// GetContents returns several files at ref, fetched in one round trip.
// Paths that do not exist are absent from the map.
func (r *Repo) GetContents(ctx context.Context, ref string, paths []string) (map[string][]byte, error) {
	return r.r.getContents(ctx, ref, paths)
}

// ListFiles returns every file under dir (recursively) at ref. dir "" or "/"
// means the whole repo.
func (r *Repo) ListFiles(ctx context.Context, ref, dir string) ([]File, error) {
	return r.r.listFiles(ctx, ref, dir)
}

// GetHistory returns up to limit commits reachable from ref that changed path
// (a file or directory, "" for any change), newest first: the same commits, in
// the same order, as `git log -n limit ref -- path`. Like git, it follows a
// merge into the parent the path came from unchanged, and lists a merge only
// when it differs from every parent.
func (r *Repo) GetHistory(ctx context.Context, ref, path string, limit int) ([]Commit, error) {
	return r.r.getHistory(ctx, ref, path, limit)
}

// GetRange returns up to limit commits reachable from toRef but not from
// fromRef, newest first: the same commits, in the same order, as
// `git log -n limit fromRef..toRef`. fromRef "" means every commit reachable
// from toRef. GetChanges(c.Parents[0], c.SHA) gives what one commit changed.
//
// Cost: with fromRef "" the walk stops after limit commits, like GetHistory.
// With fromRef set, limit only trims the result: the walk fetches every commit
// in the range plus fromRef's side down to the merge base, as git does to
// know which commits are excluded.
func (r *Repo) GetRange(ctx context.Context, fromRef, toRef string, limit int) ([]Commit, error) {
	return r.r.getRange(ctx, fromRef, toRef, limit)
}

// GetChanges returns files that differ between fromRef and toRef.
func (r *Repo) GetChanges(ctx context.Context, fromRef, toRef string) ([]Change, error) {
	return r.r.getChanges(ctx, fromRef, toRef)
}

// Download writes every file under dir at ref to w as a tar archive, with paths
// relative to dir.
func (r *Repo) Download(ctx context.Context, ref, dir string, w io.Writer) error {
	return r.r.download(ctx, ref, dir, w)
}

// Save commits files to branch and pushes, in one step. A nil value deletes
// that path. expectedSHA is the commit the branch must currently point at; ""
// creates the branch (or the first commit of an empty repo). If the branch
// moved, Save returns ErrConflict. It returns the new commit SHA.
//
// If the files leave expectedSHA's tree unchanged (same content, or deleting
// paths that do not exist), Save creates and pushes nothing and returns
// expectedSHA itself, after checking the branch is still there (ErrConflict
// if not). A result equal to expectedSHA therefore means nothing was committed.
// With expectedSHA "" it always commits, so an empty files map makes the
// empty first commit of an empty repo. SaveCommitUnchanged commits identical
// content too.
//
// The commit's author and committer are both author, at the time of the call
// (or SaveTime), and its message is message with a "\n" appended if missing
// (unless SaveExactMessage). author is written as given, without JGit's
// cleanup; Save returns an error if Name or Email contains '<', '>', '\n' or
// '\r' (see Author). BuildCommit makes the same commit without pushing it.
func (r *Repo) Save(ctx context.Context, branch, expectedSHA, message string, author Author, files map[string][]byte, opts ...SaveOption) (string, error) {
	return r.r.save(ctx, branch, expectedSHA, message, author, files, false, opts)
}

// SaveForce is Save that replaces the branch instead of extending it, like
// `git push +HEAD:refs/heads/<branch>`: it commits files on top of baseSHA
// ("" = a root commit holding only files) and points branch at that commit
// whatever the branch points at now (creating it if missing), discarding
// commits that are only on the branch. Use it for branches one writer owns
// and rewrites from scratch, e.g. a sync branch rebuilt from the default
// branch's tip. It returns ErrConflict only if the branch moves during the
// push itself; a server that forbids non-fast-forward updates rejects it.
func (r *Repo) SaveForce(ctx context.Context, branch, baseSHA, message string, author Author, files map[string][]byte, opts ...SaveOption) (string, error) {
	return r.r.save(ctx, branch, baseSHA, message, author, files, true, opts)
}

// BuiltCommit is a commit BuildCommit made in memory and did not push.
type BuiltCommit struct {
	// Commit is the new commit's id. When Created is false it is expectedSHA.
	Commit string
	// Tree is the commit's tree id (expectedSHA's tree when Created is false).
	Tree string
	// Created reports whether there is a new commit. False means Save, with
	// the same arguments and options, would commit and push nothing.
	Created bool
	// Object is the raw commit object, as `git cat-file commit` prints it;
	// nil when Created is false.
	Object []byte
	// Objects are the objects Save would push (new blobs and trees, then
	// the commit last); empty when Created is false.
	Objects []BuiltObject
}

// BuiltObject is one git object of a BuiltCommit.
type BuiltObject struct {
	ID   string
	Type string // "blob", "tree" or "commit"
	Data []byte // the object's content, without the git header
}

// BuildCommit makes the commit Save would make for the same arguments and
// options, and stops before the push: it writes nothing to the server and
// moves no branch. It reads what Save reads (expectedSHA's commit and the
// trees the edits touch), with ctx and the Repo's limits, and applies the same
// path checks, tree edits and no-commit rules. With SaveExactMessage and
// SaveTime the result is a pure function of the inputs, so a caller can
// compare it with another writer's commit without pushing.
//
// When nothing would be committed, it returns Created false and Commit equal
// to expectedSHA; unlike Save it does not check where any branch points.
// The objects are not added to the Cache.
func (r *Repo) BuildCommit(ctx context.Context, expectedSHA, message string, author Author, files map[string][]byte, opts ...SaveOption) (BuiltCommit, error) {
	if err := ctx.Err(); err != nil {
		return BuiltCommit{}, err
	}
	b, err := r.r.build(ctx, expectedSHA, message, author, files, false, opts)
	if err != nil {
		return BuiltCommit{}, err
	}
	if b.commit.IsZero() {
		return BuiltCommit{Commit: b.parent.String(), Tree: b.baseTree.String()}, nil
	}
	bc := BuiltCommit{Commit: b.commit.String(), Tree: b.root.String(), Created: true}
	for _, o := range b.objs {
		bc.Objects = append(bc.Objects, BuiltObject{ID: o.Hash().String(), Type: o.Type.String(), Data: o.Data})
	}
	bc.Object = b.objs[len(b.objs)-1].Data
	return bc, nil
}

// CreateBranch creates branch pointing at sha, a commit already in the
// repository, without making a commit. If the branch already exists it returns
// ErrConflict and changes nothing. If sha is not a commit the server has, it
// returns ErrNotFound and pushes nothing; if the commit is only in a Cache
// shared with another repository, the server rejects the push.
func (r *Repo) CreateBranch(ctx context.Context, branch, sha string) error {
	return r.r.createBranch(ctx, branch, sha)
}

// Watch calls fn for each change to branches (none = every branch, including
// ones created later) until ctx ends or fn returns an error, and returns that
// error. Git servers do not announce changes, so Watch asks for the branches'
// commits every WatchInterval, in one small request however many are watched.
// The answer grows with the branches listed (about 80 bytes each), so name the
// branches to watch on a large repository.
//
// The first check only records where the branches are; use WatchFrom to start
// from known commits. To resume after a restart, use it from the first run on:
// see WatchFrom. fn runs on Watch's goroutine, one event at a time, and the
// next check waits for it.
//
// An Event is the difference between two checks: several pushes in between are
// one Event, and a branch created and deleted in between is not seen. For the
// commits, use GetRange(OldSHA, NewSHA); after a force push OldSHA may no longer
// be on the branch.
//
// ErrAuth from the server, ErrNotFound (the repository is gone) and ErrTooLarge
// end the watch. Every other failed check is retried, with growing waits of up
// to 5 minutes (a regular check waits at least WatchInterval): network errors,
// ErrServer, ErrRateLimited and errors from AuthFunc, but also ones that waiting
// may not fix, such as an HTTP 400 or an answer that is not git's. Only
// WatchOnError sees them; without it they are silent.
//
// With RefTTL, a reported branch is resolved afresh on its next use.
func (r *Repo) Watch(ctx context.Context, branches []string, fn func(Event) error, opts ...WatchOption) error {
	return r.r.watch(ctx, branches, fn, opts)
}
