package gitq

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/facets-cloud/go-gitq/internal/gittest"
)

type fixture struct {
	srv  *gittest.Server
	url  string
	bare string
	work string
	repo *Repo
}

// newFixture builds a repo with nested files, an executable and a symlink, and
// a working clone for further commits.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv := gittest.NewServer(t)
	url := srv.NewRepo(t, "proj", map[string]string{
		"README.md":       "hello\n",
		"a/one.txt":       "one\n",
		"a/b/two.txt":     "two\n",
		"a/b/c/three.txt": "three\n",
		"z.txt":           "zed\n",
	})
	f := &fixture{srv: srv, url: url, bare: filepath.Join(srv.Root, "proj.git"), work: t.TempDir()}
	gittest.Git(t, "", "clone", "-q", f.bare, f.work)
	if err := os.WriteFile(filepath.Join(f.work, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/one.txt", filepath.Join(f.work, "link")); err != nil {
		t.Fatal(err)
	}
	f.commit(t, "add script and link")
	repo, err := Open(context.Background(), url, NewCache(64<<20, true))
	if err != nil {
		t.Fatal(err)
	}
	f.repo = repo
	return f
}

func (f *fixture) write(t *testing.T, p, content string) {
	t.Helper()
	fp := filepath.Join(f.work, p)
	if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) commit(t *testing.T, msg string) string {
	t.Helper()
	f.srv.Commit(t, f.work, msg)
	gittest.Git(t, f.work, "push", "-q", "origin", "main")
	return strings.TrimSpace(gittest.Git(t, f.work, "rev-parse", "HEAD"))
}

func (f *fixture) head(t *testing.T) string {
	return strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", "refs/heads/main"))
}

func TestNormalizeURL(t *testing.T) {
	cases := map[string]string{
		"https://github.com/o/r":          "https://github.com/o/r.git",
		"https://github.com/o/r/":         "https://github.com/o/r.git",
		"https://github.com/o/r.git":      "https://github.com/o/r.git",
		"git@github.com:o/r.git":          "https://github.com/o/r.git",
		"git@github.com:o/r":              "https://github.com/o/r.git",
		"ssh://git@github.com/o/r":        "https://github.com/o/r.git",
		"ssh://git@github.com:22/o/r.git": "https://github.com/o/r.git",
		"http://127.0.0.1:1234/proj.git":  "http://127.0.0.1:1234/proj.git",
	}
	for in, want := range cases {
		got, err := normalizeURL(in)
		if err != nil || got != want {
			t.Errorf("normalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestReads(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	head := f.head(t)

	sha, err := r.GetSHA(ctx, "main")
	if err != nil || sha != head {
		t.Fatalf("GetSHA(main) = %q, %v; want %s", sha, err, head)
	}
	if got, err := r.GetSHA(ctx, head); err != nil || got != head {
		t.Fatalf("GetSHA(sha) = %q, %v", got, err)
	}
	if _, err := r.GetSHA(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSHA(nope) err = %v", err)
	}
	gittest.Git(t, f.work, "tag", "-a", "v1", "-m", "v1")
	gittest.Git(t, f.work, "push", "-q", "origin", "v1")
	if got, err := r.GetSHA(ctx, "v1"); err != nil || got != head {
		t.Fatalf("GetSHA(v1) = %q, %v; want peeled %s", got, err, head)
	}

	gittest.Git(t, f.work, "push", "-q", "origin", "main:feature")
	br, err := r.ListBranches(ctx)
	if err != nil || !reflect.DeepEqual(br, []string{"feature", "main"}) {
		t.Fatalf("ListBranches = %v, %v", br, err)
	}

	data, err := r.GetContent(ctx, "main", "a/b/c/three.txt")
	if err != nil || string(data) != "three\n" {
		t.Fatalf("GetContent = %q, %v", data, err)
	}
	if data, err := r.GetContent(ctx, "main", "/link"); err != nil || string(data) != "a/one.txt" {
		t.Fatalf("GetContent(link) = %q, %v", data, err)
	}
	for _, p := range []string{"missing.txt", "a/b", "a/one.txt/x"} {
		if _, err := r.GetContent(ctx, "main", p); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetContent(%s) err = %v", p, err)
		}
	}
	if _, err := r.GetContent(ctx, "nobranch", "README.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetContent(bad ref) err = %v", err)
	}

	m, err := r.GetContents(ctx, "main", []string{"README.md", "a/one.txt", "nope", "a", "z.txt"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"README.md": []byte("hello\n"), "a/one.txt": []byte("one\n"), "z.txt": []byte("zed\n")}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("GetContents = %q", m)
	}

	files, err := r.ListFiles(ctx, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	modes := map[string]uint32{}
	for _, fl := range files {
		paths = append(paths, fl.Path)
		modes[fl.Path] = fl.Mode
	}
	wantPaths := []string{"README.md", "a/b/c/three.txt", "a/b/two.txt", "a/one.txt", "link", "run.sh", "z.txt"}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("ListFiles paths = %v", paths)
	}
	if modes["run.sh"] != 0o100755 || modes["link"] != 0o120000 || modes["z.txt"] != 0o100644 {
		t.Fatalf("modes = %v", modes)
	}
	blob := strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", "main:a/one.txt"))
	if files[3].SHA != blob {
		t.Fatalf("SHA %s want %s", files[3].SHA, blob)
	}
	sub, err := r.ListFiles(ctx, "main", "/a/b/")
	if err != nil || len(sub) != 2 || sub[0].Path != "a/b/c/three.txt" || sub[1].Path != "a/b/two.txt" {
		t.Fatalf("ListFiles(a/b) = %v, %v", sub, err)
	}
	if one, err := r.ListFiles(ctx, "main", "z.txt"); err != nil || len(one) != 1 || one[0].Path != "z.txt" {
		t.Fatalf("ListFiles(file) = %v, %v", one, err)
	}
	if _, err := r.ListFiles(ctx, "main", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListFiles(nope) err = %v", err)
	}
}

func TestDownload(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	check := func(dir string, want map[string]string) {
		t.Helper()
		var buf bytes.Buffer
		if err := f.repo.Download(ctx, "main", dir, &buf); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		var order []string
		tr := tar.NewReader(&buf)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			order = append(order, h.Name)
			if h.ModTime.IsZero() || time.Since(h.ModTime) > time.Hour {
				t.Errorf("%s: modtime %v", h.Name, h.ModTime)
			}
			switch h.Typeflag {
			case tar.TypeSymlink:
				got[h.Name] = "->" + h.Linkname
			default:
				b, _ := io.ReadAll(tr)
				got[h.Name] = string(b)
				if h.Name == "run.sh" && h.Mode != 0o755 {
					t.Errorf("run.sh mode %o", h.Mode)
				}
			}
		}
		if !sort.StringsAreSorted(order) {
			t.Errorf("tar not in path order: %v", order)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Download(%q) = %q", dir, got)
		}
	}
	check("", map[string]string{
		"README.md": "hello\n", "a/one.txt": "one\n", "a/b/two.txt": "two\n", "a/b/c/three.txt": "three\n",
		"z.txt": "zed\n", "run.sh": "#!/bin/sh\necho hi\n", "link": "->a/one.txt",
	})
	check("a/b", map[string]string{"two.txt": "two\n", "c/three.txt": "three\n"})
}

func TestHistoryAndChanges(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	base := f.head(t)
	var shas []string // shas[i] after commit i
	f.write(t, "a/one.txt", "one v2\n")
	shas = append(shas, f.commit(t, "edit one"))
	f.write(t, "z.txt", "zed v2\n")
	shas = append(shas, f.commit(t, "edit z"))
	f.write(t, "a/b/two.txt", "two v2\n")
	shas = append(shas, f.commit(t, "edit two\n\nwith body"))
	f.write(t, "a/one.txt", "one v3\n")
	shas = append(shas, f.commit(t, "edit one again"))

	// Small depth forces several incremental history fetches.
	r, err := Open(ctx, f.url, NewCache(64<<20, true), HistoryDepth(2))
	if err != nil {
		t.Fatal(err)
	}
	h, err := r.GetHistory(ctx, "main", "a/one.txt", 10)
	if err != nil {
		t.Fatal(err)
	}
	init := strings.TrimSpace(gittest.Git(t, f.bare, "rev-list", "--max-parents=0", "main"))
	if got := shaList(h); !reflect.DeepEqual(got, []string{shas[3], shas[0], init}) {
		t.Fatalf("history(a/one.txt) = %v", got)
	}
	if h[0].Author != "Test" || h[0].Email != "test@example.com" || h[0].Message != "edit one again" || h[0].Date.IsZero() {
		t.Fatalf("commit fields = %+v", h[0])
	}
	h, err = r.GetHistory(ctx, "main", "a", 2)
	if err != nil || !reflect.DeepEqual(shaList(h), []string{shas[3], shas[2]}) {
		t.Fatalf("history(a, 2) = %v, %v", shaList(h), err)
	}
	if h[1].Message != "edit two\n\nwith body" {
		t.Fatalf("message = %q", h[1].Message)
	}
	h, err = r.GetHistory(ctx, "main", "run.sh", 0)
	if err != nil || !reflect.DeepEqual(shaList(h), []string{base}) {
		t.Fatalf("history(run.sh) = %v, %v", shaList(h), err)
	}
	h, err = r.GetHistory(ctx, "main", "never-existed", 5)
	if err != nil || len(h) != 0 {
		t.Fatalf("history(missing) = %v, %v", h, err)
	}

	ch, err := r.GetChanges(ctx, base, "main")
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{{"M", "a/b/two.txt"}, {"M", "a/one.txt"}, {"M", "z.txt"}}
	if !reflect.DeepEqual(ch, want) {
		t.Fatalf("GetChanges = %v", ch)
	}
	// Add, delete, mode change.
	gittest.Git(t, f.work, "rm", "-q", "z.txt")
	f.write(t, "new/dir/file.txt", "x")
	if err := os.Chmod(filepath.Join(f.work, "README.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.commit(t, "mixed")
	ch, err = r.GetChanges(ctx, shas[3], "main")
	if err != nil {
		t.Fatal(err)
	}
	want = []Change{{"M", "README.md"}, {"A", "new/dir/file.txt"}, {"D", "z.txt"}}
	if !reflect.DeepEqual(ch, want) {
		t.Fatalf("GetChanges = %v", ch)
	}
}

func shaList(cs []Commit) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.SHA)
	}
	return out
}

func TestSave(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	head := f.head(t)
	author := Author{Name: "Saver", Email: "saver@example.com"}

	sha, err := r.Save(ctx, "main", head, "update files", author, map[string][]byte{
		"README.md":        []byte("hello v2\n"),
		"a/new/deep/n.txt": []byte("new\n"),
		"z.txt":            nil,
		"a/b/c/three.txt":  nil, // leaves a/b/c empty -> removed
		"does/not/exist":   nil,
		"run.sh":           []byte("#!/bin/sh\necho bye\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.head(t); got != sha {
		t.Fatalf("bare main = %s, Save returned %s", got, sha)
	}
	gittest.Git(t, f.bare, "fsck", "--strict")
	tree := gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", "main")
	wantTree := "README.md\na/b/two.txt\na/new/deep/n.txt\na/one.txt\nlink\nrun.sh\n"
	if tree != wantTree {
		t.Fatalf("ls-tree = %q", tree)
	}
	if got := gittest.Git(t, f.bare, "cat-file", "-p", "main:README.md"); got != "hello v2\n" {
		t.Fatalf("README = %q", got)
	}
	if got := gittest.Git(t, f.bare, "ls-tree", "main", "run.sh"); !strings.HasPrefix(got, "100755") {
		t.Fatalf("run.sh lost exec mode: %q", got)
	}
	if got := gittest.Git(t, f.bare, "log", "-1", "--format=%an <%ae>|%s|%P", "main"); got != "Saver <saver@example.com>|update files|"+head+"\n" {
		t.Fatalf("log = %q", got)
	}
	// The pushed history is what a normal clone sees.
	clone := t.TempDir()
	gittest.Git(t, "", "clone", "-q", f.url, clone)
	if b, err := os.ReadFile(filepath.Join(clone, "a/new/deep/n.txt")); err != nil || string(b) != "new\n" {
		t.Fatalf("clone n.txt = %q, %v", b, err)
	}

	if data, err := r.GetContent(ctx, "main", "README.md"); err != nil || string(data) != "hello v2\n" {
		t.Fatalf("GetContent after save = %q, %v", data, err)
	}
	if _, err := r.GetContent(ctx, sha, "z.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted file err = %v", err)
	}

	// Stale expected SHA.
	if _, err := r.Save(ctx, "main", head, "stale", author, map[string][]byte{"x": []byte("x")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale save err = %v", err)
	}
	if f.head(t) != sha {
		t.Fatal("stale save moved the branch")
	}

	// New branch with no parent.
	nb, err := r.Save(ctx, "fresh", "", "root commit", author, map[string][]byte{"only.txt": []byte("only\n")})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.GetSHA(ctx, "fresh"); err != nil || got != nb {
		t.Fatalf("GetSHA(fresh) = %s, %v", got, err)
	}
	if got := gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", "fresh"); got != "only.txt\n" {
		t.Fatalf("fresh tree = %q", got)
	}
	// Creating an existing branch with "" conflicts.
	if _, err := r.Save(ctx, "fresh", "", "again", author, map[string][]byte{"a": []byte("a")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("recreate branch err = %v", err)
	}
	// Chained save on top of our own commit uses the cache.
	if _, err := r.Save(ctx, "fresh", nb, "second", author, map[string][]byte{"two.txt": []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", "fresh"); got != "only.txt\ntwo.txt\n" {
		t.Fatalf("fresh tree = %q", got)
	}
}

func TestCreateBranch(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	head := f.head(t)

	if err := r.CreateBranch(ctx, "feature", head); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Git(t, f.bare, "rev-parse", "refs/heads/feature"); got != head+"\n" {
		t.Fatalf("feature = %q, want %s", got, head)
	}
	if got, err := r.GetSHA(ctx, "feature"); err != nil || got != head {
		t.Fatalf("GetSHA(feature) = %s, %v", got, err)
	}
	gittest.Git(t, f.bare, "fsck", "--strict")

	// An existing branch is left alone.
	if err := r.CreateBranch(ctx, "main", head); !errors.Is(err, ErrConflict) {
		t.Fatalf("existing branch err = %v, want ErrConflict", err)
	}
	if err := r.CreateBranch(ctx, "refs/heads/feature", head); !errors.Is(err, ErrConflict) {
		t.Fatalf("recreate err = %v, want ErrConflict", err)
	}

	// A commit the server does not have, and bad input, push nothing.
	if err := r.CreateBranch(ctx, "ghost", strings.Repeat("ab", 20)); err == nil {
		t.Fatal("unknown commit: no error")
	}
	if err := r.CreateBranch(ctx, "bad", "not-a-sha"); err == nil {
		t.Fatal("bad sha: no error")
	}
	if err := r.CreateBranch(ctx, "", head); err == nil {
		t.Fatal("empty branch: no error")
	}
	if got := gittest.Git(t, f.bare, "for-each-ref", "--format=%(refname)", "refs/heads/ghost", "refs/heads/bad"); got != "" {
		t.Fatalf("refs created: %q", got)
	}

	// A branch with a slash, then a Save on top of it.
	if err := r.CreateBranch(ctx, "team/x", head); err != nil {
		t.Fatal(err)
	}
	sha, err := r.Save(ctx, "team/x", head, "on the new branch", Author{Name: "a", Email: "a@example.com"},
		map[string][]byte{"new.txt": []byte("n\n")})
	if err != nil {
		t.Fatal(err)
	}
	if got := gittest.Git(t, f.bare, "log", "-1", "--format=%P", "team/x"); got != head+"\n" {
		t.Fatalf("parent = %q, want %s (save %s)", got, head, sha)
	}
}

// TestLostRaceIsConflict: the branch changes after the server advertised its
// refs and before it applies the push. git then says only "failed to update
// ref"; the caller must still get ErrConflict, and the other write must stay.
func TestLostRaceIsConflict(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	head := f.head(t)
	other := strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", head+"^"))
	var before func()
	r, err := Open(ctx, f.url, NewCache(64<<20, true), HTTPClient(&http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if before != nil && req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/git-receive-pack") {
			before()
		}
		return http.DefaultTransport.RoundTrip(req)
	})}))
	if err != nil {
		t.Fatal(err)
	}
	at := func(branch string) string {
		return strings.TrimSpace(gittest.Git(t, f.bare, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch))
	}

	before = func() { gittest.Git(t, f.bare, "update-ref", "refs/heads/race", other) }
	if err := r.CreateBranch(ctx, "race", head); !errors.Is(err, ErrConflict) {
		t.Errorf("CreateBranch: err = %v, want ErrConflict", err)
	}
	if got := at("race"); got != other {
		t.Errorf("race is at %s, want the other writer's %s", got, other)
	}

	before = func() { gittest.Git(t, f.bare, "update-ref", "refs/heads/main", other) }
	_, err = r.Save(ctx, "main", head, "m", Author{Name: "a", Email: "a@example.com"}, map[string][]byte{"q": []byte("q")})
	if !errors.Is(err, ErrConflict) {
		t.Errorf("Save: err = %v, want ErrConflict", err)
	}
	if got := at("main"); got != other {
		t.Errorf("main is at %s, want the other writer's %s", got, other)
	}

	// A rejection that is not a race is not a conflict: team cannot be created
	// beside team/x.
	before = nil
	gittest.Git(t, f.bare, "update-ref", "refs/heads/team/x", head)
	if err := r.CreateBranch(ctx, "team", head); err == nil || errors.Is(err, ErrConflict) {
		t.Errorf("CreateBranch(team): err = %v, want a rejection that is not ErrConflict", err)
	}
}

// TestBranchNameCannotChangeThePush: a NUL ends the ref name in a push command,
// so "nul\x00..." used to create the branch "nul".
func TestBranchNameCannotChangeThePush(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	head := f.head(t)
	refs := gittest.Git(t, f.bare, "for-each-ref")
	for _, name := range []string{"nul\x00agent=x", "a b", "a\nb", "a\x7fb"} {
		if err := f.repo.CreateBranch(ctx, name, head); err == nil {
			t.Errorf("CreateBranch(%q): no error", name)
		}
		if _, err := f.repo.Save(ctx, name, "", "m", Author{Name: "a", Email: "a@example.com"}, map[string][]byte{"q": []byte("q")}); err == nil {
			t.Errorf("Save(%q): no error", name)
		}
	}
	if got := gittest.Git(t, f.bare, "for-each-ref"); got != refs {
		t.Errorf("refs changed:\n%s\nwant\n%s", got, refs)
	}
}

func TestSaveEmptyRepo(t *testing.T) {
	ctx := context.Background()
	srv := gittest.NewServer(t)
	url := srv.NewRepo(t, "empty", nil)
	r, err := Open(ctx, url, NewCache(64<<20, true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.GetSHA(ctx, "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSHA on empty repo err = %v", err)
	}
	sha, err := r.Save(ctx, "main", "", "first", Author{Name: "A", Email: "a@x"}, map[string][]byte{"d/f.txt": []byte("f")})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := r.GetContent(ctx, sha, "d/f.txt"); err != nil || string(data) != "f" {
		t.Fatalf("GetContent = %q, %v", data, err)
	}
}

func TestOpenNotFound(t *testing.T) {
	srv := gittest.NewServer(t)
	_, err := Open(context.Background(), srv.URL+"/nope.git", NewCache(0, true))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open(missing) err = %v", err)
	}
}

func TestSaveNoop(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	author := Author{Name: "Saver", Email: "saver@example.com"}
	head := f.head(t)
	for name, files := range map[string]map[string][]byte{
		"same content":       {"README.md": []byte("hello\n"), "run.sh": []byte("#!/bin/sh\necho hi\n")},
		"delete missing":     {"does/not/exist": nil},
		"nothing":            nil,
		"same + del missing": {"a/b/two.txt": []byte("two\n"), "a/nope": nil},
		"delete below file":  {"README.md/x": nil, "run.sh/a/b": nil},
	} {
		sha, err := r.Save(ctx, "main", head, "noop", author, files)
		if err != nil || sha != head {
			t.Fatalf("%s: Save = %s, %v; want %s, nil", name, sha, err, head)
		}
		if f.head(t) != head {
			t.Fatalf("%s: no-op Save moved the branch", name)
		}
	}
	// A no-op against a stale expectedSHA still conflicts.
	f.write(t, "z.txt", "moved\n")
	moved := f.commit(t, "move main")
	if _, err := r.Save(ctx, "main", head, "noop", author, map[string][]byte{"README.md": []byte("hello\n")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale no-op err = %v, want ErrConflict", err)
	}
	// ... and against a branch that does not exist.
	if _, err := r.Save(ctx, "gone", moved, "noop", author, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing-branch no-op err = %v, want ErrConflict", err)
	}
	if f.head(t) != moved {
		t.Fatal("stale no-op moved the branch")
	}
	// A real change still commits.
	sha, err := r.Save(ctx, "main", moved, "change", author, map[string][]byte{"README.md": []byte("new\n")})
	if err != nil || sha == moved || f.head(t) != sha {
		t.Fatalf("Save after no-op = %s, %v", sha, err)
	}
}

func TestSaveEmptyRepoInitThenNoop(t *testing.T) {
	ctx := context.Background()
	srv := gittest.NewServer(t)
	url := srv.NewRepo(t, "empty", nil)
	r, err := Open(ctx, url, NewCache(64<<20, true))
	if err != nil {
		t.Fatal(err)
	}
	author := Author{Name: "A", Email: "a@x"}
	sha, err := r.Save(ctx, "main", "", "Initialising repo", author, nil)
	if err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(srv.Root, "empty.git")
	if got := gittest.Git(t, bare, "log", "-1", "--format=%T %P|%s", "main"); got != "4b825dc642cb6eb9a060e54bf8d69288fbee4904 |Initialising repo\n" {
		t.Fatalf("init commit = %q", got)
	}
	if again, err := r.Save(ctx, "main", sha, "noop", author, nil); err != nil || again != sha {
		t.Fatalf("no-op on empty tree = %s, %v; want %s", again, err, sha)
	}
}

func TestSaveForce(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.repo
	author := Author{Name: "Sync", Email: "sync@example.com"}
	base := f.head(t)
	sync := func() string { return strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", "refs/heads/sync")) }
	// manual parks a commit on sync on top of whatever it is at, as a person would.
	manual := func(msg string) string {
		gittest.Git(t, f.work, "fetch", "-q", "origin")
		gittest.Git(t, f.work, "checkout", "-q", "-B", "sync", "origin/main")
		if out := gittest.Git(t, f.work, "ls-remote", "origin", "refs/heads/sync"); out != "" {
			gittest.Git(t, f.work, "reset", "-q", "--hard", "origin/sync")
		}
		f.write(t, "manual.txt", msg)
		f.srv.Commit(t, f.work, msg)
		gittest.Git(t, f.work, "push", "-q", "origin", "sync")
		gittest.Git(t, f.work, "checkout", "-q", "main")
		return sync()
	}
	check := func(sha string) {
		t.Helper()
		if got := sync(); got != sha {
			t.Fatalf("sync = %s, SaveForce returned %s", got, sha)
		}
		if got := gittest.Git(t, f.bare, "log", "-1", "--format=%P|%an", "sync"); got != base+"|Sync\n" {
			t.Fatalf("sync commit parent|author = %q, want %s|Sync", got, base)
		}
		tree := gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", "sync")
		if strings.Contains(tree, "manual.txt") || !strings.Contains(tree, "sync.json") || !strings.Contains(tree, "a/b/two.txt") {
			t.Fatalf("sync tree = %q", tree)
		}
		gittest.Git(t, f.bare, "fsck", "--strict")
	}
	files := map[string][]byte{"sync.json": []byte("{}\n")}

	// Missing branch: created on top of base.
	sha, err := r.SaveForce(ctx, "sync", base, "sync", author, files)
	if err != nil {
		t.Fatal(err)
	}
	check(sha)

	// Someone parks a commit on the branch: it is discarded, not built on.
	m1 := manual("parked\n")
	sha, err = r.SaveForce(ctx, "sync", base, "sync", author, files)
	if err != nil {
		t.Fatal(err)
	}
	check(sha)
	if gittest.Git(t, f.bare, "branch", "--contains", m1) != "" {
		t.Fatal("parked commit still reachable from a branch")
	}

	// The branch moves underneath after our cache saw it: still replaced.
	if _, err := r.GetSHA(ctx, "sync"); err != nil {
		t.Fatal(err)
	}
	manual("parked again\n")
	sha, err = r.SaveForce(ctx, "sync", base, "sync", author, files)
	if err != nil {
		t.Fatal(err)
	}
	check(sha)
	if got, err := r.GetSHA(ctx, "sync"); err != nil || got != sha {
		t.Fatalf("GetSHA(sync) = %s, %v", got, err)
	}

	// Plain Save still refuses to rewrite.
	if _, err := r.Save(ctx, "sync", base, "cas", author, files); !errors.Is(err, ErrConflict) {
		t.Fatalf("Save over moved branch err = %v, want ErrConflict", err)
	}

	// baseSHA "" makes a root commit with only the files.
	root, err := r.SaveForce(ctx, "sync", "", "root", author, files)
	if err != nil {
		t.Fatal(err)
	}
	if got := gittest.Git(t, f.bare, "log", "-1", "--format=%P", "sync"); got != "\n" || sync() != root {
		t.Fatalf("root SaveForce parent = %q", got)
	}
	if got := gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", "sync"); got != "sync.json\n" {
		t.Fatalf("root tree = %q", got)
	}

	// A server that forbids rewrites rejects it: not a conflict to retry.
	gittest.Git(t, f.bare, "config", "receive.denyNonFastForwards", "true")
	_, err = r.SaveForce(ctx, "sync", base, "denied", author, files)
	if err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("denied SaveForce err = %v, want a rejection", err)
	}
	if sync() != root {
		t.Fatal("denied SaveForce moved the branch")
	}
}

func TestSaveForceNoopResets(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	author := Author{Name: "Sync", Email: "sync@example.com"}
	base := f.head(t)
	// A parked commit on sync, on top of base.
	gittest.Git(t, f.work, "checkout", "-q", "-b", "sync")
	f.write(t, "parked.txt", "parked\n")
	parked := f.commit(t, "parked")
	gittest.Git(t, f.work, "push", "-q", "origin", "sync")
	gittest.Git(t, f.work, "checkout", "-q", "main")
	// Files equal base's content: still a new commit on base, branch reset.
	sha, err := f.repo.SaveForce(ctx, "sync", base, "sync", author, map[string][]byte{"README.md": []byte("hello\n")})
	if err != nil {
		t.Fatal(err)
	}
	if sha == base || sha == parked {
		t.Fatalf("SaveForce no-op returned %s (base %s, parked %s), want a new commit", sha, base, parked)
	}
	if got := strings.TrimSpace(gittest.Git(t, f.bare, "rev-parse", "refs/heads/sync")); got != sha {
		t.Fatalf("sync = %s, want %s", got, sha)
	}
	if got := gittest.Git(t, f.bare, "log", "-1", "--format=%P", "sync"); got != base+"\n" {
		t.Fatalf("sync parent = %q, want %s", got, base)
	}
	if strings.Contains(gittest.Git(t, f.bare, "ls-tree", "-r", "--name-only", "sync"), "parked.txt") {
		t.Fatal("parked commit's file survived the reset")
	}
}
