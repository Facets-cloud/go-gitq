package gitq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata" // the vectors name zones; CI images may have no zoneinfo

	"github.com/facets-cloud/go-gitq/internal/gittest"
	"github.com/facets-cloud/go-gitq/internal/object"
)

// exactVectors is testdata/exact-commits.json: commits JGit's CommitBuilder
// made on top of one seed commit. Every case has source "jgit": it was recorded
// with real JGit by testdata/jgit/RecordVectors.java (see testdata/jgit/README.md).
type exactVectors struct {
	Seed struct {
		Files []struct {
			Path       string `json:"path"`
			Content    string `json:"content"`
			Executable bool   `json:"executable"`
		} `json:"files"`
		Message string `json:"message"`
		Commit  string `json:"commit"`
	} `json:"seed"`
	Cases []struct {
		Name   string `json:"name"`
		Source string `json:"source"`
		Files  []struct {
			Path    string  `json:"path"`
			Content *string `json:"content"` // nil deletes
		} `json:"files"`
		Message string `json:"message"`
		Author  Author `json:"author"`
		Time    int64  `json:"time"`
		Zone    string `json:"zone"`   // IANA name or fixed ±hhmm
		Commit  string `json:"commit"` // "" = no commit
		Tree    string `json:"tree"`
		Object  string `json:"object"` // the raw commit object
	} `json:"cases"`
}

func loadExactVectors(t *testing.T) exactVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/exact-commits.json")
	if err != nil {
		t.Fatal(err)
	}
	var v exactVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func zone(t *testing.T, z string) *time.Location {
	t.Helper()
	if strings.HasPrefix(z, "+") || strings.HasPrefix(z, "-") {
		h, err1 := strconv.Atoi(z[1:3])
		m, err2 := strconv.Atoi(z[3:5])
		if err1 != nil || err2 != nil || len(z) != 5 {
			t.Fatalf("bad zone %q", z)
		}
		off := (h*60 + m) * 60
		if z[0] == '-' {
			off = -off
		}
		return time.FixedZone("", off)
	}
	loc, err := time.LoadLocation(z)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// seedExact makes the vectors' seed commit, with git's fixed ident and time,
// as main of a new repo on srv, and returns the bare repo's path.
func seedExact(t *testing.T, srv *gittest.Server, v exactVectors) string {
	t.Helper()
	srv.NewRepo(t, "exact", nil)
	bare := filepath.Join(srv.Root, "exact.git")
	env := []string{"GIT_DIR=" + bare, "GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=seed", "GIT_AUTHOR_EMAIL=seed@harness.test", "GIT_AUTHOR_DATE=1700000000 +0000",
		"GIT_COMMITTER_NAME=seed", "GIT_COMMITTER_EMAIL=seed@harness.test", "GIT_COMMITTER_DATE=1700000000 +0000"}
	git := func(stdin string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), env...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	var info strings.Builder
	for _, f := range v.Seed.Files {
		mode := "100644"
		if f.Executable {
			mode = "100755"
		}
		fmt.Fprintf(&info, "%s %s\t%s\n", mode, git(f.Content, "hash-object", "-w", "--stdin"), f.Path)
	}
	git(info.String(), "update-index", "--add", "--index-info")
	seed := git(v.Seed.Message, "commit-tree", git("", "write-tree"))
	if seed != v.Seed.Commit {
		t.Fatalf("seed commit = %s, want %s", seed, v.Seed.Commit)
	}
	git("", "update-ref", "refs/heads/main", seed)
	return bare
}

// TestSaveExactCommit: with SaveExactMessage, SaveTime and SaveCommitUnchanged,
// Save makes the very commit (same object bytes, same id) JGit makes for the
// same change, message, ident and time, and no commit where JGit makes none.
func TestSaveExactCommit(t *testing.T) {
	ctx := context.Background()
	v := loadExactVectors(t)
	srv := gittest.NewServer(t)
	bare := seedExact(t, srv, v)
	r, err := Open(ctx, srv.URL+"/exact.git", NewCache(64<<20, true))
	if err != nil {
		t.Fatal(err)
	}
	seed := v.Seed.Commit
	jgit := 0
	for i, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			if c.Source == "jgit" {
				jgit++
			}
			branch := fmt.Sprintf("case-%d", i)
			gittest.Git(t, bare, "update-ref", "refs/heads/"+branch, seed)
			files := map[string][]byte{}
			for _, f := range c.Files {
				if f.Content == nil {
					files[f.Path] = nil
				} else {
					files[f.Path] = []byte(*f.Content)
				}
			}
			when := time.Unix(c.Time, 0).In(zone(t, c.Zone))
			sha, err := r.Save(ctx, branch, seed, c.Message, c.Author, files,
				SaveExactMessage(), SaveTime(when), SaveCommitUnchanged())
			if err != nil {
				t.Fatal(err)
			}
			tip := strings.TrimSpace(gittest.Git(t, bare, "rev-parse", "refs/heads/"+branch))
			if c.Commit == "" {
				if sha != seed || tip != seed {
					t.Fatalf("Save = %s, branch at %s; want no commit (%s)", sha, tip, seed)
				}
				return
			}
			if sha != c.Commit || tip != c.Commit {
				t.Errorf("Save = %s, branch at %s; want %s", sha, tip, c.Commit)
			}
			if got := gittest.Git(t, bare, "cat-file", "commit", sha); got != c.Object {
				t.Errorf("commit object:\n got %q\nwant %q", got, c.Object)
			}
			if got := strings.TrimSpace(gittest.Git(t, bare, "rev-parse", sha+"^{tree}")); got != c.Tree {
				t.Errorf("tree = %s, want %s", got, c.Tree)
			}
		})
	}
	if jgit != len(v.Cases) {
		t.Fatalf("%d of %d cases recorded from JGit, want all", jgit, len(v.Cases))
	}
	gittest.Git(t, bare, "fsck", "--strict")
}

// TestSaveExactCommitData checks the commit bytes alone against every vector,
// without a server.
func TestSaveExactCommitData(t *testing.T) {
	v := loadExactVectors(t)
	for _, c := range v.Cases {
		if c.Commit == "" {
			continue
		}
		tree, err1 := object.ParseHash(c.Tree)
		parent, err2 := object.ParseHash(v.Seed.Commit)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: bad hashes: %v, %v", c.Name, err1, err2)
		}
		got := commitData(tree, parent, c.Author, time.Unix(c.Time, 0).In(zone(t, c.Zone)), c.Message, true)
		if !bytes.Equal(got, []byte(c.Object)) {
			t.Errorf("%s:\n got %q\nwant %q", c.Name, got, c.Object)
		}
	}
}

// TestSaveOptionsSeparately: each option changes only its own part, and
// without options Save is unchanged.
func TestSaveOptionsSeparately(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	author := Author{Name: "Saver", Email: "saver@example.com"}
	head := f.head(t)
	same := map[string][]byte{"README.md": []byte("hello\n")}

	// Default: a newline is added and identical content is not committed.
	if sha, err := r.Save(ctx, "main", head, "msg", author, same); err != nil || sha != head {
		t.Fatalf("default no-op Save = %s, %v", sha, err)
	}
	before := time.Now().Unix()
	sha, err := r.Save(ctx, "main", head, "msg", author, map[string][]byte{"README.md": []byte("v2\n")})
	if err != nil {
		t.Fatal(err)
	}
	obj := gittest.Git(t, f.bare, "cat-file", "commit", sha)
	if !strings.HasSuffix(obj, "\n\nmsg\n") {
		t.Fatalf("default message: %q", obj)
	}
	if ts, _ := strconv.ParseInt(strings.Fields(gittest.Git(t, f.bare, "log", "-1", "--format=%at %ct", sha))[0], 10, 64); ts < before-1 {
		t.Fatalf("default time %d is before the call (%d)", ts, before)
	}

	// SaveCommitUnchanged alone: identical content commits, with the parent's tree.
	head = sha
	sha, err = r.Save(ctx, "main", head, "again", author, map[string][]byte{"README.md": []byte("v2\n")}, SaveCommitUnchanged())
	if err != nil || sha == head || f.head(t) != sha {
		t.Fatalf("SaveCommitUnchanged = %s, %v", sha, err)
	}
	if got, want := gittest.Git(t, f.bare, "rev-parse", sha+"^{tree}"), gittest.Git(t, f.bare, "rev-parse", head+"^{tree}"); got != want {
		t.Fatalf("tree changed: %s vs %s", got, want)
	}
	if obj := gittest.Git(t, f.bare, "cat-file", "commit", sha); !strings.HasSuffix(obj, "\n\nagain\n") {
		t.Fatalf("message without SaveExactMessage: %q", obj)
	}
	// ... but deletes of missing paths alone, or nothing, still commit nothing.
	head = sha
	for _, files := range []map[string][]byte{{"no/such": nil}, {}, nil} {
		if got, err := r.Save(ctx, "main", head, "x", author, files, SaveCommitUnchanged()); err != nil || got != head {
			t.Fatalf("SaveCommitUnchanged with %v = %s, %v; want %s", files, got, err, head)
		}
	}
	// ... and a stale expectedSHA still conflicts, in both cases.
	stale := headParent(t, f, head)
	for _, files := range []map[string][]byte{same, {"no/such": nil}} {
		if _, err := r.Save(ctx, "main", stale, "x", author, files, SaveCommitUnchanged()); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale SaveCommitUnchanged with %v: err = %v, want ErrConflict", files, err)
		}
	}

	// SaveTime alone, in a zone with a negative offset.
	ny := time.Date(2025, 12, 31, 23, 59, 59, 999, time.FixedZone("", -(4*3600+30*60)))
	sha, err = r.Save(ctx, "main", head, "timed", author, map[string][]byte{"t": []byte("t")}, SaveTime(ny))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("Saver <saver@example.com> %d -0430", ny.Unix())
	if obj := gittest.Git(t, f.bare, "cat-file", "commit", sha); !strings.Contains(obj, "\nauthor "+want+"\ncommitter "+want+"\n") || !strings.HasSuffix(obj, "\n\ntimed\n") {
		t.Fatalf("SaveTime commit: %q", obj)
	}

	// SaveExactMessage alone.
	head = sha
	sha, err = r.Save(ctx, "main", head, "no newline", author, map[string][]byte{"t": []byte("u")}, SaveExactMessage())
	if err != nil {
		t.Fatal(err)
	}
	if obj := gittest.Git(t, f.bare, "cat-file", "commit", sha); !strings.HasSuffix(obj, "\n\nno newline") {
		t.Fatalf("SaveExactMessage commit: %q", obj)
	}
	gittest.Git(t, f.bare, "fsck", "--strict")

	// SaveForce takes the options too.
	fs, err := r.SaveForce(ctx, "forced", head, "forced", author, nil, SaveExactMessage(), SaveTime(ny))
	if err != nil {
		t.Fatal(err)
	}
	if obj := gittest.Git(t, f.bare, "cat-file", "commit", fs); !strings.Contains(obj, "\nauthor "+want+"\n") || !strings.HasSuffix(obj, "\n\nforced") {
		t.Fatalf("SaveForce commit: %q", obj)
	}
}

func headParent(t *testing.T, f *fixture, sha string) string {
	t.Helper()
	return strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", sha+"^"))
}

// pushCounter opens url with a client that counts requests to receive-pack
// (the push advertisement and the push itself).
func pushCounter(t *testing.T, url string) (*Repo, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	r, err := Open(context.Background(), url, NewCache(64<<20, true), HTTPClient(&http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/git-receive-pack") || req.URL.Query().Get("service") == "git-receive-pack" {
			n.Add(1)
		}
		return http.DefaultTransport.RoundTrip(req)
	})}))
	if err != nil {
		t.Fatal(err)
	}
	return r, &n
}

// TestBuildCommitExact: BuildCommit makes, without pushing, the very commit
// every vector records (id, tree and object bytes), and none where it records none.
func TestBuildCommitExact(t *testing.T) {
	ctx := context.Background()
	v := loadExactVectors(t)
	srv := gittest.NewServer(t)
	bare := seedExact(t, srv, v)
	r, pushes := pushCounter(t, srv.URL+"/exact.git")
	seed := v.Seed.Commit
	seedTree := strings.TrimSpace(gittest.Git(t, bare, "rev-parse", seed+"^{tree}"))
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			files := map[string][]byte{}
			for _, f := range c.Files {
				if f.Content == nil {
					files[f.Path] = nil
				} else {
					files[f.Path] = []byte(*f.Content)
				}
			}
			when := time.Unix(c.Time, 0).In(zone(t, c.Zone))
			b, err := r.BuildCommit(ctx, seed, c.Message, c.Author, files,
				SaveExactMessage(), SaveTime(when), SaveCommitUnchanged())
			if err != nil {
				t.Fatal(err)
			}
			if c.Commit == "" {
				if b.Created || b.Commit != seed || b.Tree != seedTree || b.Object != nil || len(b.Objects) != 0 {
					t.Fatalf("BuildCommit = %+v; want no commit (%s)", b, seed)
				}
				return
			}
			if !b.Created || b.Commit != c.Commit || b.Tree != c.Tree {
				t.Errorf("BuildCommit = %s (tree %s, created %v); want %s (tree %s)", b.Commit, b.Tree, b.Created, c.Commit, c.Tree)
			}
			if string(b.Object) != c.Object {
				t.Errorf("commit object:\n got %q\nwant %q", b.Object, c.Object)
			}
			last := b.Objects[len(b.Objects)-1]
			if last.ID != b.Commit || last.Type != "commit" || !bytes.Equal(last.Data, b.Object) {
				t.Errorf("last object = %s %s, want the commit %s", last.Type, last.ID, b.Commit)
			}
			for _, o := range b.Objects {
				typ := map[string]object.Type{"blob": object.TypeBlob, "tree": object.TypeTree, "commit": object.TypeCommit}[o.Type]
				if got := object.HashOf(typ, o.Data).String(); typ == 0 || got != o.ID {
					t.Errorf("object %s %s hashes to %s", o.Type, o.ID, got)
				}
			}
		})
	}
	if n := pushes.Load(); n != 0 {
		t.Errorf("BuildCommit made %d receive-pack requests, want 0", n)
	}
	if tip := strings.TrimSpace(gittest.Git(t, bare, "rev-parse", "refs/heads/main")); tip != seed {
		t.Errorf("main moved to %s", tip)
	}
}

// TestBuildCommitNoWrite: BuildCommit sends no receive-pack request, moves no
// branch and adds no object to the server; Save with the same inputs then
// pushes exactly that commit and those objects.
func TestBuildCommitNoWrite(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r, pushes := pushCounter(t, f.url)
	head := f.head(t)
	author := Author{Name: "Builder", Email: "builder@example.com"}
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("", 5*3600+30*60))
	files := map[string][]byte{"a/b/new.txt": []byte("new\n"), "z.txt": nil, "README.md": []byte("hello again\n")}
	opts := []SaveOption{SaveExactMessage(), SaveTime(when)}

	b, err := r.BuildCommit(ctx, head, "built", author, files, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if !b.Created || b.Commit == head {
		t.Fatalf("BuildCommit = %+v", b)
	}
	if n := pushes.Load(); n != 0 {
		t.Fatalf("BuildCommit made %d receive-pack requests, want 0", n)
	}
	if got := f.head(t); got != head {
		t.Fatalf("main moved: %s, want %s", got, head)
	}
	for _, o := range b.Objects {
		if out, err := exec.Command("git", "--git-dir", f.bare, "cat-file", "-e", o.ID).CombinedOutput(); err == nil {
			t.Errorf("server has %s %s after BuildCommit (%s)", o.Type, o.ID, out)
		}
	}
	// No commit when nothing changes, and no ref check: Created false, expectedSHA back.
	if nb, err := r.BuildCommit(ctx, head, "x", author, map[string][]byte{"README.md": []byte("hello\n")}); err != nil || nb.Created || nb.Commit != head {
		t.Fatalf("unchanged BuildCommit = %+v, %v", nb, err)
	}
	// Same path checks as Save.
	if _, err := r.BuildCommit(ctx, head, "x", author, map[string][]byte{"../x": []byte("x")}); err == nil {
		t.Fatal("BuildCommit accepted ../x")
	}
	// A cancelled context reads nothing.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.BuildCommit(cctx, head, "x", author, files, opts...); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled BuildCommit: err = %v", err)
	}
	if n := pushes.Load(); n != 0 {
		t.Fatalf("BuildCommit made %d receive-pack requests, want 0", n)
	}

	sha, err := r.Save(ctx, "main", head, "built", author, files, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if sha != b.Commit || f.head(t) != b.Commit {
		t.Fatalf("Save = %s, want BuildCommit's %s", sha, b.Commit)
	}
	if pushes.Load() == 0 {
		t.Fatal("the counter saw no receive-pack request from Save")
	}
	if got := gittest.Git(t, f.bare, "cat-file", "commit", sha); got != string(b.Object) {
		t.Fatalf("pushed commit:\n got %q\nwant %q", got, b.Object)
	}
	for _, o := range b.Objects {
		if got := gittest.Git(t, f.bare, "cat-file", o.Type, o.ID); got != string(o.Data) {
			t.Errorf("pushed %s %s differs", o.Type, o.ID)
		}
	}
	gittest.Git(t, f.bare, "fsck", "--strict")
}

// TestAuthorRefused: Save, SaveForce and BuildCommit refuse an author Name or
// Email with '<', '>', '\n' or '\r', and push nothing.
func TestAuthorRefused(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r, pushes := pushCounter(t, f.url)
	head := f.head(t)
	files := map[string][]byte{"new.txt": []byte("new\n")}
	entry := map[string]func(Author) error{
		"Save": func(a Author) error {
			_, err := r.Save(ctx, "main", head, "m", a, files)
			return err
		},
		"SaveForce": func(a Author) error {
			_, err := r.SaveForce(ctx, "forced", head, "m", a, files)
			return err
		},
		"BuildCommit": func(a Author) error {
			_, err := r.BuildCommit(ctx, head, "m", a, files)
			return err
		},
	}
	for name, call := range entry {
		for _, c := range []string{"<", ">", "\n", "\r"} {
			for _, a := range []Author{
				{Name: "Jane" + c + "Doe", Email: "jane@example.com"},
				{Name: c + "Jane Doe", Email: "jane@example.com"},
				{Name: "Jane Doe", Email: "jane@example.com" + c},
				{Name: "Jane Doe", Email: c + "jane@example.com"},
			} {
				if err := call(a); err == nil || !strings.Contains(err.Error(), "gitq: author ") {
					t.Errorf("%s with author %q: err = %v, want an author error", name, a, err)
				}
			}
		}
	}
	if n := pushes.Load(); n != 0 {
		t.Fatalf("refused authors made %d receive-pack requests, want 0", n)
	}
	if got := f.head(t); got != head {
		t.Fatalf("main moved to %s", got)
	}
	// Everything else is written as given: no trimming, unicode kept.
	valid := Author{Name: " Jané  D. ", Email: "\tj@example.com"}
	for name, call := range entry {
		if err := call(valid); err != nil {
			t.Errorf("%s with author %q: %v", name, valid, err)
		}
	}
	if obj := gittest.Git(t, f.bare, "cat-file", "commit", "main"); !strings.Contains(obj, "\nauthor  Jané  D.  <\tj@example.com> ") {
		t.Fatalf("author not written as given: %q", obj)
	}
}

// TestSaveDirectoryDelete: a nil value for a directory path deletes the
// directory by default, and is a no-op with SaveCommitUnchanged (as in JGit,
// whose index holds no directory entries).
func TestSaveDirectoryDelete(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	author := Author{Name: "Saver", Email: "saver@example.com"}
	head := f.head(t)
	tree := func(rev string) string {
		return strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", rev+"^{tree}"))
	}
	ls := func(rev string) string { return gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", rev) }

	// With SaveCommitUnchanged: a directory delete alone commits nothing,
	// from Save and BuildCommit alike...
	for _, dir := range []string{"a", "a/b", "a/b/c"} {
		files := map[string][]byte{dir: nil}
		if sha, err := r.Save(ctx, "main", head, "x", author, files, SaveCommitUnchanged()); err != nil || sha != head {
			t.Fatalf("Save deleting %s with SaveCommitUnchanged = %s, %v; want %s", dir, sha, err, head)
		}
		if b, err := r.BuildCommit(ctx, head, "x", author, files, SaveCommitUnchanged()); err != nil || b.Created || b.Commit != head {
			t.Fatalf("BuildCommit deleting %s with SaveCommitUnchanged = %+v, %v", dir, b, err)
		}
	}
	// ... and next to a write, the directory stays.
	sha, err := r.Save(ctx, "main", head, "x", author, map[string][]byte{"a/b": nil, "new.txt": []byte("n\n")}, SaveCommitUnchanged())
	if err != nil || sha == head {
		t.Fatalf("Save = %s, %v", sha, err)
	}
	if got, want := ls(sha), ls(head)+"new.txt\n"; !sameLines(got, want) {
		t.Fatalf("files after write + directory delete:\n%s\nwant\n%s", got, want)
	}
	// SaveForce with the option keeps the directory too.
	fs, err := r.SaveForce(ctx, "forced", head, "x", author, map[string][]byte{"a": nil}, SaveCommitUnchanged())
	if err != nil || tree(fs) != tree(head) {
		t.Fatalf("SaveForce deleting a with SaveCommitUnchanged = %s, %v; want %s's tree", fs, err, head)
	}

	// Default: the whole directory goes, as before.
	head = sha
	sha, err = r.Save(ctx, "main", head, "x", author, map[string][]byte{"a/b": nil})
	if err != nil || sha == head {
		t.Fatalf("default Save deleting a/b = %s, %v", sha, err)
	}
	if got := ls(sha); strings.Contains(got, "a/b/") || !strings.Contains(got, "a/one.txt") {
		t.Fatalf("default Save deleting a/b left:\n%s", got)
	}
	gittest.Git(t, f.bare, "fsck", "--strict")
}

func sameLines(a, b string) bool {
	x, y := strings.Fields(a), strings.Fields(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}
