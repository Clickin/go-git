package object

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/utils/diff"
	dmp "github.com/sergi/go-diff/diffmatchpatch"
)

// ErrMergeConflict also covers merges requiring unsupported resolution policies.
var ErrMergeConflict = errors.New("merge conflict")

// MergeTreeOptions controls base selection. A non-nil zero Base means an
// empty tree (e.g. replaying a root commit); otherwise Base names a commit.
type MergeTreeOptions struct {
	Base                    *plumbing.Hash
	AllowUnrelatedHistories bool
}

// MergeTree writes only objects, never refs or the index. It returns the
// merged tree ID or an error wrapping ErrMergeConflict, not conflict markers.
func MergeTree(ctx context.Context, s storer.EncodedObjectStorer, left, right plumbing.Hash, opts MergeTreeOptions) (plumbing.Hash, error) {
	a, err := GetCommit(s, left)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	b, err := GetCommit(s, right)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return mergeCommits(ctx, s, a, b, opts, 0)
}

func mergeCommits(ctx context.Context, s storer.EncodedObjectStorer, a, b *Commit, opts MergeTreeOptions, depth int) (plumbing.Hash, error) {
	if err := ctx.Err(); err != nil {
		return plumbing.ZeroHash, err
	}
	var base plumbing.Hash
	if opts.Base != nil {
		if !opts.Base.IsZero() {
			c, err := GetCommit(s, *opts.Base)
			if err != nil {
				return base, err
			}
			base = c.TreeHash
		}
	} else {
		bases, err := a.MergeBase(b)
		if err != nil {
			return base, err
		}
		if len(bases) > 0 && a.TreeHash == b.TreeHash {
			return a.TreeHash, nil
		}
		switch len(bases) {
		case 0:
			if !opts.AllowUnrelatedHistories {
				return base, fmt.Errorf("%w: unrelated histories", ErrMergeConflict)
			}
		case 1:
			base = bases[0].TreeHash
		case 2:
			if depth >= 32 {
				return base, fmt.Errorf("%w: recursive base depth", ErrMergeConflict)
			}
			base, err = mergeCommits(ctx, s, bases[0], bases[1], MergeTreeOptions{AllowUnrelatedHistories: true}, depth+1)
			if err != nil {
				return plumbing.ZeroHash, fmt.Errorf("virtual base: %w", err)
			}
		default:
			return base, fmt.Errorf("%w: ambiguous virtual base order", ErrMergeConflict)
		}
	}
	switch {
	case a.TreeHash == b.TreeHash || b.TreeHash == base:
		return a.TreeHash, nil
	case a.TreeHash == base:
		return b.TreeHash, nil
	}
	return mergeTrees(ctx, s, [3]plumbing.Hash{base, a.TreeHash, b.TreeHash})
}

type mergeFiles map[string]TreeEntry

var (
	errAmbiguousRename = fmt.Errorf("%w: ambiguous rename", ErrMergeConflict)
	errRenameLimit     = fmt.Errorf("%w: rename limit", ErrMergeConflict)
)

// Only pair unambiguous sources and destinations. Directory moves with new
// entries on the opposite side require ort's implicit move policy.
func mergeRenames(ctx context.Context, s storer.EncodedObjectStorer, base, side, other mergeFiles) (map[string]string, error) {
	t := &Tree{s: s}
	var changes Changes
	for name, e := range base {
		if _, ok := side[name]; !ok {
			changes = append(changes, &Change{From: ChangeEntry{Name: name, Tree: t, TreeEntry: e}})
		}
	}
	if len(changes) == 0 {
		return nil, nil
	}
	for name, e := range side {
		if _, ok := base[name]; !ok {
			changes = append(changes, &Change{To: ChangeEntry{Name: name, Tree: t, TreeEntry: e}})
		}
	}
	changes, err := detectGitRenames(ctx, changes, true)
	if err != nil {
		return nil, err
	}
	moves := map[string]string{}
	movedDirs := map[string]bool{}
	for _, c := range changes {
		if c.From == empty || c.To == empty {
			continue
		}
		moves[c.From.Name] = c.To.Name
		for dir := path.Dir(c.From.Name); dir != "."; dir = path.Dir(dir) {
			if !strings.HasPrefix(c.To.Name, dir+"/") {
				movedDirs[dir] = true
			}
		}
	}
	if len(movedDirs) > 0 {
		for name := range other {
			if _, ok := base[name]; ok {
				continue
			}
			for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
				if movedDirs[dir] {
					return nil, fmt.Errorf("%w: directory rename", ErrMergeConflict)
				}
			}
		}
	}
	return moves, nil
}

func readMergeFiles(ctx context.Context, s storer.EncodedObjectStorer, h plumbing.Hash) (mergeFiles, error) {
	files := mergeFiles{}
	if h.IsZero() {
		return files, nil
	}
	tree, err := GetTree(s, h)
	if err != nil {
		return nil, err
	}
	w := NewTreeWalker(tree, true, nil)
	defer w.Close()
	w.skipPathValidation = true
	emptyTree := plumbing.NewHasher(h.Format(), plumbing.TreeObject, 0).Sum()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, e, err := w.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if e.Name == "" || e.Name == "." || e.Name == ".." || strings.Contains(e.Name, "/") {
			return nil, ErrMergeConflict
		}
		if e.Mode == filemode.Dir {
			if e.Hash == emptyTree {
				return nil, fmt.Errorf("%w: empty directory", ErrMergeConflict)
			}
			continue
		}
		if _, ok := files[name]; ok {
			return nil, fmt.Errorf("%w: duplicate entry", ErrMergeConflict)
		}
		e.Name = ""
		files[name] = e
	}
	return files, nil
}

func mergeTrees(ctx context.Context, s storer.EncodedObjectStorer, ids [3]plumbing.Hash) (plumbing.Hash, error) {
	var trees [3]mergeFiles
	attributes := false
	for i, id := range ids {
		files, err := readMergeFiles(ctx, s, id)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		trees[i] = files
		for name := range files {
			if path.Base(name) == ".gitattributes" {
				attributes = true
			}
		}
	}
	base, a, b := trees[0], trees[1], trees[2]
	ra, err := mergeRenames(ctx, s, base, a, b)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	rb, err := mergeRenames(ctx, s, base, b, a)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	for old := range base {
		x, y := ra[old], rb[old]
		if x == "" && y == "" {
			continue
		}
		dst := x
		if dst == "" {
			dst = y
		}
		if x != "" && y != "" && x != y {
			return plumbing.ZeroHash, fmt.Errorf("%w: rename/rename", ErrMergeConflict)
		}
		if x == "" && a[old].Hash.IsZero() || y == "" && b[old].Hash.IsZero() {
			return plumbing.ZeroHash, fmt.Errorf("%w: rename/delete", ErrMergeConflict)
		}
		if x == "" || y == "" {
			other := a
			if y == "" {
				other = b
			}
			if _, exists := other[dst]; exists {
				return plumbing.ZeroHash, fmt.Errorf("%w: rename/add", ErrMergeConflict)
			}
			other[dst] = other[old]
			delete(other, old)
		}
		base[dst] = base[old]
		delete(base, old)
	}
	out := mergeFiles{}
	for name := range b {
		if _, ok := a[name]; !ok {
			a[name] = TreeEntry{}
		}
	}
	for name, left := range a {
		if err := ctx.Err(); err != nil {
			return plumbing.ZeroHash, err
		}
		e, err := mergeEntry(s, base[name], left, b[name], attributes)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if !e.Hash.IsZero() {
			out[name] = e
		}
	}
	return out.write(s)
}

func mergeEntry(s storer.EncodedObjectStorer, base, a, b TreeEntry, attributes bool) (TreeEntry, error) {
	switch {
	case a == b || b == base:
		return a, nil
	case a == base:
		return b, nil
	}
	regular := func(e TreeEntry) bool { return e.Mode == filemode.Regular || e.Mode == filemode.Executable }
	if !regular(a) || !regular(b) || !regular(base) {
		return TreeEntry{}, fmt.Errorf("%w: add/delete or type", ErrMergeConflict)
	}
	if a.Mode == base.Mode {
		a.Mode = b.Mode
	}
	switch {
	case a.Hash == b.Hash || b.Hash == base.Hash:
		return a, nil
	case a.Hash == base.Hash:
		a.Hash = b.Hash
		return a, nil
	}
	if attributes {
		return TreeEntry{}, fmt.Errorf("%w: merge attributes", ErrMergeConflict)
	}
	var content [3]string
	for i, e := range []TreeEntry{base, a, b} {
		blob, err := GetBlob(s, e.Hash)
		if err != nil {
			return TreeEntry{}, err
		}
		if blob.Size > 8<<20 {
			return TreeEntry{}, fmt.Errorf("%w: large content", ErrMergeConflict)
		}
		data, err := NewFile("", e.Mode, blob).Contents()
		if err != nil {
			return TreeEntry{}, err
		}
		if strings.IndexByte(data[:min(8000, len(data))], 0) >= 0 {
			return TreeEntry{}, fmt.Errorf("%w: binary", ErrMergeConflict)
		}
		content[i] = data
	}
	merged, ok := mergeText(content[0], content[1], content[2])
	if !ok {
		return TreeEntry{}, fmt.Errorf("%w: overlapping edits", ErrMergeConflict)
	}
	obj := s.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	obj.SetSize(int64(len(merged)))
	w, err := obj.Writer()
	if err != nil {
		return TreeEntry{}, err
	}
	_, err = io.WriteString(w, merged)
	if err = errors.Join(err, w.Close()); err != nil {
		return TreeEntry{}, err
	}
	a.Hash, err = s.SetEncodedObject(obj)
	return a, err
}

// Xdiff's merge style treats touching edit ranges as overlapping, including
// insertions at either boundary. Identical replacements are applied once.
type mergeEdit struct {
	start, end  int
	replacement string
}

func mergeEdits(base, side string) []mergeEdit {
	var edits []mergeEdit
	pos := 0
	for _, d := range diff.Histogram(base, side) {
		if d.Type == dmp.DiffEqual {
			pos += len(d.Text)
			continue
		}
		if len(edits) == 0 || edits[len(edits)-1].end != pos {
			edits = append(edits, mergeEdit{start: pos, end: pos})
		}
		e := &edits[len(edits)-1]
		if d.Type == dmp.DiffDelete {
			pos += len(d.Text)
			e.end = pos
		} else {
			e.replacement = d.Text
		}
	}
	return edits
}

func mergeText(base, left, right string) (string, bool) {
	a, b := mergeEdits(base, left), mergeEdits(base, right)
	var out strings.Builder
	pos := 0
	for len(a)+len(b) > 0 {
		if len(a) == 0 || len(b) > 0 && b[0].start < a[0].start {
			a, b = b, a
		}
		e := a[0]
		a = a[1:]
		if len(b) > 0 && e.end >= b[0].start {
			if e != b[0] {
				return "", false
			}
			b = b[1:]
		}
		out.WriteString(base[pos:e.start])
		out.WriteString(e.replacement)
		pos = e.end
	}
	out.WriteString(base[pos:])
	return out.String(), true
}

// Build each directory once, children before parents.
func (files mergeFiles) write(s storer.EncodedObjectStorer) (plumbing.Hash, error) {
	dirs := map[string]*Tree{".": {}}
	var order []string
	for name, e := range files {
		dir := path.Dir(name)
		for p := dir; dirs[p] == nil; p = path.Dir(p) {
			if _, exists := files[p]; exists {
				return plumbing.ZeroHash, fmt.Errorf("%w: file/directory", ErrMergeConflict)
			}
			dirs[p] = &Tree{}
			order = append(order, p)
		}
		e.Name = path.Base(name)
		dirs[dir].Entries = append(dirs[dir].Entries, e)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(order)))
	var root plumbing.Hash
	for _, dir := range append(order, ".") {
		t := dirs[dir]
		sort.Sort(TreeEntrySorter(t.Entries))
		o := s.NewEncodedObject()
		if err := t.EncodeBare(o); err != nil {
			return plumbing.ZeroHash, err
		}
		h, err := s.SetEncodedObject(o)
		if err != nil {
			return h, err
		}
		if dir == "." {
			root = h
			continue
		}
		parent := dirs[path.Dir(dir)]
		parent.Entries = append(parent.Entries, TreeEntry{Name: path.Base(dir), Mode: filemode.Dir, Hash: h})
	}
	return root, nil
}
