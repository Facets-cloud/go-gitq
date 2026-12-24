package gitq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/facets-cloud/go-gitq/internal/object"
	"github.com/facets-cloud/go-gitq/internal/pack"
	"github.com/facets-cloud/go-gitq/internal/wire"
)

// editNode is one path component of the requested edits.
type editNode struct {
	leaf     bool
	data     []byte // nil with leaf = delete
	children map[string]*editNode
}

func buildEdits(files map[string][]byte) (*editNode, error) {
	root := &editNode{children: map[string]*editNode{}}
	for orig, data := range files {
		p := cleanPath(orig)
		if p == "" || strings.HasPrefix(p, "../") || p == ".." {
			return nil, fmt.Errorf("gitq: invalid path %q", orig)
		}
		parts := strings.Split(p, "/")
		n := root
		for i, part := range parts {
			if n.leaf {
				return nil, fmt.Errorf("gitq: path %q conflicts with another file in the same save", orig)
			}
			child, ok := n.children[part]
			if !ok {
				child = &editNode{}
				n.children[part] = child
			}
			if i == len(parts)-1 {
				if child.children != nil || child.leaf {
					return nil, fmt.Errorf("gitq: path %q conflicts with another file in the same save", orig)
				}
				child.leaf, child.data = true, data
			} else if child.children == nil {
				if child.leaf {
					return nil, fmt.Errorf("gitq: path %q conflicts with another file in the same save", orig)
				}
				child.children = map[string]*editNode{}
			}
			n = child
		}
	}
	return root, nil
}

// applyEdits rewrites tree h (zero = none) with the edits in n, appending newly
// created objects to objs. It returns the new tree hash, or zero if the tree is
// empty. With keepDirs a delete of a directory is a no-op (SaveCommitUnchanged).
func (r *repo) applyEdits(ctx context.Context, h object.Hash, n *editNode, keepDirs bool, objs *[]object.Object) (object.Hash, error) {
	var entries []object.TreeEntry
	if !h.IsZero() {
		es, err := r.tree(ctx, h)
		if err != nil {
			return object.ZeroHash, err
		}
		entries = append(entries, es...)
	}
	for name, child := range n.children {
		i, exists := findEntry(entries, name)
		var cur object.TreeEntry
		if exists {
			cur = entries[i]
		}
		var ne object.TreeEntry
		keep := false
		if child.leaf {
			if child.data != nil {
				bh := object.HashOf(object.TypeBlob, child.data)
				mode := object.ModeFile
				if exists && !isDir(cur.Mode) && cur.Mode != object.ModeSubmodule {
					mode = cur.Mode
				}
				if !exists || cur.Hash != bh {
					*objs = append(*objs, object.Object{Type: object.TypeBlob, Data: child.data})
				}
				ne, keep = object.TreeEntry{Name: name, Mode: mode, Hash: bh}, true
			} else if keepDirs && exists && isDir(cur.Mode) {
				// JGit deletes only paths its index holds, and a
				// directory is not one: the directory stays.
				ne, keep = cur, true
			}
		} else {
			var sub object.Hash
			if exists && isDir(cur.Mode) {
				sub = cur.Hash
			}
			nh, err := r.applyEdits(ctx, sub, child, keepDirs, objs)
			if err != nil {
				return object.ZeroHash, err
			}
			switch {
			case !nh.IsZero():
				ne, keep = object.TreeEntry{Name: name, Mode: object.ModeDir, Hash: nh}, true
			case exists && !isDir(cur.Mode):
				// Only deletes below a file, of paths that cannot exist:
				// the file stays.
				ne, keep = cur, true
			}
		}
		switch {
		case keep && exists:
			entries[i] = ne
		case keep:
			entries = append(entries, ne)
		case exists:
			entries = append(entries[:i], entries[i+1:]...)
		}
	}
	if len(entries) == 0 {
		return object.ZeroHash, nil
	}
	data := object.EncodeTree(entries)
	th := object.HashOf(object.TypeTree, data)
	if th != h {
		*objs = append(*objs, object.Object{Type: object.TypeTree, Data: data})
	}
	return th, nil
}

// built is a commit made in memory and not pushed.
type built struct {
	parent, baseTree, root object.Hash
	commit                 object.Hash // zero: nothing to commit
	objs                   []object.Object
}

// build makes, without pushing, the commit save would push: files on top of
// expectedSHA ("" = a root commit). If nothing changed (and force and
// SaveCommitUnchanged do not ask for a commit anyway) b.commit is zero and
// b.objs is empty. It reads (the parent and the trees it edits) but writes nothing.
func (r *repo) build(ctx context.Context, expectedSHA, message string, author Author, files map[string][]byte, force bool, opts []SaveOption) (*built, error) {
	var cfg saveConfig
	for _, o := range opts {
		o(&cfg)
	}
	if err := checkAuthor(author); err != nil {
		return nil, err
	}
	edits, err := buildEdits(files)
	if err != nil {
		return nil, err
	}
	b := &built{}
	if expectedSHA != "" {
		if b.parent, err = object.ParseHash(strings.ToLower(expectedSHA)); err != nil {
			return nil, fmt.Errorf("gitq: expectedSHA: %w", err)
		}
		c, err := r.commit(ctx, b.parent)
		if err != nil {
			return nil, err
		}
		b.baseTree = c.Tree
	}

	var objs []object.Object
	root, err := r.applyEdits(ctx, b.baseTree, edits, cfg.commitUnchanged, &objs)
	if err != nil {
		return nil, err
	}
	if root.IsZero() { // everything deleted: commit the empty tree
		empty := object.Object{Type: object.TypeTree, Data: []byte{}}
		root = empty.Hash()
		objs = append(objs, empty)
	}
	b.root = root
	if !force && !b.parent.IsZero() && root == b.baseTree && !(cfg.commitUnchanged && writes(files)) {
		// Nothing changed: no commit. SaveForce skips this: it must reset
		// the branch onto base regardless. SaveCommitUnchanged too, when a
		// path is written.
		return b, nil
	}
	when := cfg.when
	if when.IsZero() {
		when = time.Now()
	}
	cobj := object.Object{Type: object.TypeCommit, Data: commitData(root, b.parent, author, when, message, cfg.exactMessage)}
	b.objs = append(objs, cobj)
	b.commit = cobj.Hash()
	return b, nil
}

// save commits files on top of expectedSHA ("" = a root commit) and points
// branch at it: only if branch is at expectedSHA, or, with force, whatever it is at.
func (r *repo) save(ctx context.Context, branch, expectedSHA, message string, author Author, files map[string][]byte, force bool, opts []SaveOption) (string, error) {
	branch, err := branchName(branch)
	if err != nil {
		return "", err
	}
	b, err := r.build(ctx, expectedSHA, message, author, files, force, opts)
	if err != nil {
		return "", err
	}
	parent, objs, ch := b.parent, b.objs, b.commit
	if ch.IsZero() {
		// Nothing changed: no commit, no push. Still honour expectedSHA.
		cur, err := r.lsRef(ctx, "refs/heads/"+branch)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", err
		}
		if cur != parent {
			return "", fmt.Errorf("%w: %s is at %s, expected %s", ErrConflict, branch, cur, parent)
		}
		return parent.String(), nil
	}

	var buf bytes.Buffer
	if err := pack.Encode(&buf, objs); err != nil {
		return "", fmt.Errorf("gitq: encoding pack: %w", err)
	}
	upd := wire.RefUpdate{Name: "refs/heads/" + branch, Old: parent, New: ch, Force: force}
	if err := r.wc.Push(ctx, []wire.RefUpdate{upd}, buf.Bytes()); err != nil {
		r.forgetRef(branch)
		var rej *wire.RejectedError
		if errors.As(err, &rej) {
			if !force {
				if cerr := r.moved(ctx, branch, parent); cerr != nil {
					return "", cerr
				}
			}
			return "", fmt.Errorf("gitq: push to %s rejected: %w", branch, err)
		}
		return "", mapErr(err)
	}
	r.forgetRef(branch)

	m := make(map[object.Hash]object.Object, len(objs))
	for _, o := range objs {
		m[o.Hash()] = o
	}
	r.addObjects(m)
	return ch.String(), nil
}

// commitData is the commit object Save writes: tree, the parent (none if
// zero), author as both author and committer at when, a blank line and the
// message, with a "\n" appended to a non-empty one that lacks it unless exact.
func commitData(tree, parent object.Hash, author Author, when time.Time, message string, exact bool) []byte {
	if !exact && message != "" && !strings.HasSuffix(message, "\n") {
		message += "\n"
	}
	sig := object.Signature{Name: author.Name, Email: author.Email, When: when}
	commit := &object.Commit{Tree: tree, Author: sig, Committer: sig, Message: message}
	if !parent.IsZero() {
		commit.Parents = []object.Hash{parent}
	}
	return object.EncodeCommit(commit)
}

// checkAuthor refuses a Name or Email that would break the commit's author and
// committer lines: '<' and '>' delimit the email, and a line break ends the
// header. JGit's PersonIdent drops '<', '>' and '\n' instead; go-gitq writes
// what it is given, so it refuses them, and '\r' too.
func checkAuthor(a Author) error {
	for _, f := range []struct{ field, v string }{{"name", a.Name}, {"email", a.Email}} {
		if i := strings.IndexAny(f.v, "<>\n\r"); i >= 0 {
			return fmt.Errorf("gitq: author %s %q contains %q", f.field, f.v, f.v[i])
		}
	}
	return nil
}

// writes reports whether files writes any path (a non-nil value).
func writes(files map[string][]byte) bool {
	for _, data := range files {
		if data != nil {
			return true
		}
	}
	return false
}

// branchName is branch without refs/heads/. Control characters and spaces are
// refused here because they would change the push command itself (a NUL ends
// the ref name); the server checks git's other naming rules.
func branchName(branch string) (string, error) {
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch == "" {
		return "", errors.New("gitq: empty branch name")
	}
	if strings.ContainsFunc(branch, func(c rune) bool { return c <= ' ' || c == 0x7f }) {
		return "", fmt.Errorf("gitq: invalid branch name %q", branch)
	}
	return branch, nil
}

// moved returns an ErrConflict if branch is not at want (zero: missing), and
// nil if it is or that cannot be read. A server that loses the race between its
// ref check and its update says only "failed to update ref", as it does for
// other failures, so a rejected push has to look.
func (r *repo) moved(ctx context.Context, branch string, want object.Hash) error {
	cur, err := r.lsRef(ctx, "refs/heads/"+branch)
	if err != nil && !errors.Is(err, ErrNotFound) || cur == want {
		return nil
	}
	return fmt.Errorf("%w: %s is at %s, expected %s", ErrConflict, branch, cur, want)
}

func (r *repo) createBranch(ctx context.Context, branch, sha string) error {
	branch, err := branchName(branch)
	if err != nil {
		return err
	}
	h, err := object.ParseHash(strings.ToLower(sha))
	if err != nil {
		return fmt.Errorf("gitq: sha: %w", err)
	}
	if _, err := r.commit(ctx, h); err != nil { // the server must have the commit
		return err
	}
	// A ref creation still sends a pack, with no objects: every object is already there.
	var buf bytes.Buffer
	if err := pack.Encode(&buf, nil); err != nil {
		return fmt.Errorf("gitq: encoding pack: %w", err)
	}
	err = r.wc.Push(ctx, []wire.RefUpdate{{Name: "refs/heads/" + branch, New: h}}, buf.Bytes())
	r.forgetRef(branch)
	if err != nil {
		var rej *wire.RejectedError
		if errors.As(err, &rej) {
			if cerr := r.moved(ctx, branch, object.ZeroHash); cerr != nil {
				return cerr
			}
			return fmt.Errorf("gitq: creating %s rejected: %w", branch, err)
		}
		return mapErr(err)
	}
	return nil
}
