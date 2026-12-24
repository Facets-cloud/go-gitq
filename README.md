# go-gitq

Read and write remote git repositories from Go without cloning or checking out.

gitq speaks the git smart-HTTP protocol (v2) directly. It fetches only the tree
objects it needs to know what files exist, then fetches file contents by hash on
demand, in batches. Everything fetched is cached in memory and content-addressed,
so repeat reads at a commit SHA never go back to the server.

```go
cache := gitq.NewCache(256 << 20, true) // create once per process, share across repos
repo, err := gitq.Open(ctx, "https://github.com/hashicorp/terraform", cache)

sha, _   := repo.GetSHA(ctx, "main")
data, _  := repo.GetContent(ctx, sha, "README.md")
many, _  := repo.GetContents(ctx, sha, []string{"go.mod", "main.go"})
files, _ := repo.ListFiles(ctx, sha, "internal/command")   // File{Path, SHA, Mode}
log, _   := repo.GetHistory(ctx, sha, "internal/command/apply.go", 10)
diff, _  := repo.GetChanges(ctx, "v1.9.0", "main")         // Change{Status A|M|D, Path}
new, _   := repo.GetRange(ctx, lastSynced, "main", 0)      // git log lastSynced..main; Commit.Parents
_         = repo.Download(ctx, sha, "internal/command", w) // tar
branches, _ := repo.ListBranches(ctx)

newSHA, err := repo.Save(ctx, "main", sha, "update config", gitq.Author{Name: "Bot", Email: "bot@example.com"},
	map[string][]byte{
		"config/app.json": []byte(`{"replicas": 3}`),
		"old.txt":         nil, // delete
	})
if errors.Is(err, gitq.ErrConflict) { /* branch moved; re-read and retry */ }
err = repo.CreateBranch(ctx, "feature", sha)  // a branch at an existing commit; ErrConflict if it exists

// Rebuild a branch you own from main's tip, discarding whatever is on it
// (git push +HEAD:refs/heads/sync).
syncSHA, err := repo.SaveForce(ctx, "sync", sha, "sync from registry", author, files)
```

The cache is required, and it is the only place fetched data lives: file
contents, directory listings and commits all share the byte budget you give it,
and the least recently used are evicted (and fetched again if needed). File
contents can be stored compressed (source code shrinks 3-5x). Objects are keyed
by hash, so one cache shared by all repos is safe and dedupes identical files.
`cache.Stats()` reports usage. Size it to hold at least the directory listings
of your largest repo at one commit (a few MB for hashicorp/terraform).

`GetHistory` returns what `git log -n limit ref -- path` returns, including
across merges. `GetRange` returns what `git log -n limit from..to` returns.
Each `Commit` lists its `Parents`, so `GetChanges(c.Parents[0], c.SHA)` is
what that commit changed.

A `Save` that changes nothing (same content, or deleting missing paths)
creates no commit and pushes nothing; it returns `expectedSHA`, or
`ErrConflict` if the branch has moved.

To reproduce another writer's commit byte for byte (the same commit id JGit
makes for the same change, say), pass all three `SaveOption`s:

```go
sha, err := repo.Save(ctx, "main", sha, msg, author, files,
	gitq.SaveExactMessage(),     // no "\n" appended to msg
	gitq.SaveTime(when),         // author and committer time, with when's zone offset
	gitq.SaveCommitUnchanged())  // commit identical content too (not only-missing deletes)
```

`Author` is written as given. `Save`, `SaveForce` and `BuildCommit` return an
error if `Name` or `Email` contains `<`, `>`, `\n` or `\r`, but they do not
clean names up. JGit's `PersonIdent` does: it trims leading and trailing
whitespace (and other characters up to space), then drops `<`, `>` and `\n`.
A caller that must match JGit applies that cleanup to the author first.

With `SaveCommitUnchanged`, a nil value for a directory path deletes nothing
(JGit's index has no directory entries, so it is a missing path there); without
it, the whole directory is deleted.

`BuildCommit` takes the same arguments (without the branch) and options and
stops before the push: it returns the commit id, tree id, raw commit object
and new objects Save would push, so they can be compared with another
writer's commit without writing anything to the server.

`Watch` reports branches being created, moved or deleted, so callers need no
polling loop of their own:

```go
err := repo.Watch(ctx, []string{"main"}, func(e gitq.Event) error { // no names = every branch
	log.Printf("%s: %s -> %s", e.Branch, e.OldSHA, e.NewSHA) // "" = did not exist / deleted
	return store(e.Branch, e.NewSHA)                         // save every event, deletions too
}, gitq.WatchFrom(saved)) // optional: resume from the saved branch -> SHA map
```

To resume after a restart, pass `WatchFrom` from the first run on, with an empty
map then: it reports every branch once, so the saved map is complete. Without
that, branches that had not moved are reported as created after the restart.

Git servers do not push changes to clients, so `Watch` checks every 10 seconds
(`WatchInterval`) with one small request for all the branches. The answer grows
with the branches listed, so name the branches on a large repository.

`Watch` returns on `ErrAuth` from the server, `ErrNotFound` and `ErrTooLarge`. It
retries every other error with growing waits, including ones that waiting may not
fix (an HTTP 400, say). Only `WatchOnError` sees them; without it they are silent.

If something else can tell that the repository changed (a webhook, a queue, the
program that pushed), pass a channel with `WatchTrigger`: each signal makes
`Watch` check at once, and the regular checks remain as a safety net.

A `ref` is a branch, tag or full commit SHA. `File.SHA` changes only when that
file's content changes, so callers can skip unchanged files cheaply.

## Requirements and limits

- HTTPS only. `git@host:owner/repo` URLs are accepted and rewritten to HTTPS.
- The server must support protocol v2 with partial-clone filters (GitHub, GitLab,
  Gitea/Forgejo do). Others fail `Open` with `ErrUnsupported`.
- Auth: `gitq.Token(tok)`, `gitq.BasicAuth(user, pass)`, or
  `gitq.AuthFunc(func(*http.Request) error)`, called on every request, for
  tokens that rotate (GitHub App installation tokens).
- Memory: `gitq.MaxFileSize(n)` (default 100 MiB), `gitq.MaxFetchSize(n)`
  (default 512 MiB) and `gitq.MaxRefsSize(n)` (default 16 MiB, for the
  capability advertisement, ls-refs answers and push responses) bound what a
  server can make gitq allocate. Packs are decoded as they stream in; sizes are
  checked before allocating, and exceeding a limit fails with `ErrTooLarge`.
- Errors match with `errors.Is`: `ErrNotFound` (ref, file, or a commit id the
  server does not have), `ErrConflict`, `ErrAuth`, `ErrRateLimited`,
  `ErrServer` (HTTP 5xx, status in the message), `ErrTooLarge`,
  `ErrUnsupported`. Request errors name the request path, never the
  repository URL, so credentials in the URL (`https://<token>@host/...`) stay
  out of them.
- Go 1.24 or later.
- Not supported: SSH, LFS content, submodule contents, merges, signed commits.

## Layout

```
gitq.go, repo.go      public API and its implementation
watch.go              Watch: branch changes, by polling or on a signal
internal/wire         smart-HTTP client: ls-refs, fetch (v2), push (receive-pack)
internal/pack         packfile decode (incl. deltas) and encode
internal/object       commit/tree/blob encoding and hashing
internal/gittest      local git-http-backend server for tests
testdata              commits recorded from JGit, for the SaveOption tests
testdata/jgit         the Java program that records them (README.md: how to re-run)
examples/terraform    timed walkthrough against hashicorp/terraform
```

## Try it

```
go test -short -race ./...                   # offline tests (needs the git binary)
go test ./...                                # plus live tests against GitHub
go test ./internal/pack -run '^$' -fuzz FuzzDecode -fuzztime 60s
go run ./examples/terraform -compare         # timings vs the git CLI
go run ./examples/hostcheck <repo-url>...    # every read call against any host
GITQ_LIVE=1 go test -run '^$' -bench . -benchtime 5x
```

Live tests with credentials run per host when its variables are set
(`HOST` is `GITHUB`, `GHE`, `GITLAB`, `GITLAB_SELF` or `BITBUCKET`):

```
GITQ_TEST_<HOST>_URL=https://...  GITQ_TEST_<HOST>_TOKEN=...  [GITQ_TEST_<HOST>_USER=...]
GITQ_TEST_WRITE=1   # also Save to a throwaway branch, branch it, then delete both
go test -run TestLiveHosts -v .
```

## License

MIT, see [LICENSE](LICENSE).
