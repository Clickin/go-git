package revwalk

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// Limit same-path hints independently of the size of the repository.
const maxPreferredBases = 8192

// objectWalk holds the state for a single Objects computation.
type objectWalk struct {
	s          storer.EncodedObjectStorer
	shallows   map[plumbing.Hash]struct{}
	wantsQueue []*object.Commit
	havesQueue []*object.Commit
	wantsSeen  map[plumbing.Hash]struct{}
	havesSeen  map[plumbing.Hash]struct{}
	// seen holds objects that are already in result or excluded by the
	// haves side (haves tips and edge parents), with the type they were
	// seen as: their own for commits and tags, the one their tree entry
	// mode implies for trees and blobs. Only a shallower visit under
	// a depth filter can reveal new entries below a seen tree.
	// Objects filter omits are seen too, but not in result.
	seen   map[plumbing.Hash]plumbing.ObjectType
	result []plumbing.Hash
	// A reachability query consumes matches instead of collecting the pack.
	pending map[plumbing.Hash]plumbing.ObjectType

	// For thin fetches remember the matching path at the newest common tip.
	preferred map[plumbing.Hash]plumbing.Hash
	baseTree  plumbing.Hash
	filter    Filter
	// Like Git’s seen_at_depth, but absent for haves, which are never revisited.
	seenAtDepth map[plumbing.Hash]uint64
	// given holds the commits among the wants, which filter never omits.
	given map[plumbing.Hash]struct{}
}

func newObjectWalk(s storer.EncodedObjectStorer) (*objectWalk, error) {
	shallows, err := shallowSet(s)
	if err != nil {
		return nil, err
	}

	return &objectWalk{
		s:         s,
		shallows:  shallows,
		wantsSeen: make(map[plumbing.Hash]struct{}),
		havesSeen: make(map[plumbing.Hash]struct{}),
		seen:      make(map[plumbing.Hash]plumbing.ObjectType),
	}, nil
}

func shallowSet(s storer.EncodedObjectStorer) (map[plumbing.Hash]struct{}, error) {
	ss, ok := s.(storer.ShallowStorer)
	if !ok {
		return map[plumbing.Hash]struct{}{}, nil
	}

	hashes, err := ss.Shallow()
	if err != nil {
		return nil, err
	}

	set := make(map[plumbing.Hash]struct{}, len(hashes))
	for _, h := range hashes {
		set[h] = struct{}{}
	}

	return set, nil
}

func (w *objectWalk) record(h plumbing.Hash) {
	if w.pending == nil {
		w.result = append(w.result, h)
	} else if want, ok := w.pending[h]; ok && want == w.seen[h] {
		delete(w.pending, h)
	}
}

// seedWants resolves each want hash and enqueues commits for walking.
// Non-commit objects (blobs, trees, tags) are added directly to the result.
func (w *objectWalk) seedWants(wants []plumbing.Hash) error {
	for i := 0; i < len(wants); i++ {
		if w.pending != nil && len(w.pending) == 0 {
			return nil
		}
		h := wants[i]
		if _, ok := w.wantsSeen[h]; ok {
			continue
		}
		if _, ok := w.seen[h]; ok {
			continue
		}

		o, err := w.s.EncodedObject(plumbing.AnyObject, h)
		if err != nil {
			return fmt.Errorf("getting wanted object %s: %w", h, err)
		}

		switch o.Type() {
		case plumbing.CommitObject:
			c, err := object.DecodeCommit(w.s, o)
			if err != nil {
				return fmt.Errorf("decoding commit %s: %w", h, err)
			}
			w.wantsSeen[h] = struct{}{}
			if w.filter.OmitCommits {
				w.given[h] = struct{}{}
			}
			insertSorted(&w.wantsQueue, c)
		case plumbing.TagObject:
			tag, err := object.DecodeTag(w.s, o)
			if err != nil {
				return fmt.Errorf("decoding tag %s: %w", h, err)
			}
			w.seen[tag.Hash] = plumbing.TagObject
			w.record(tag.Hash)
			wants = append(wants, tag.Target)
		case plumbing.TreeObject:
			t, err := object.GetTree(w.s, h)
			if err != nil {
				return fmt.Errorf("getting tree %s: %w", h, err)
			}
			if err := w.collectTree(t, true, 0); err != nil {
				return err
			}
		case plumbing.BlobObject:
			w.seen[h] = plumbing.BlobObject
			w.record(h)
		default:
			return fmt.Errorf("unsupported object type %s for %s", o.Type(), h)
		}
	}
	return nil
}

// seedHaves enqueues each have commit and pre-populates seen with all
// tree/blob objects reachable from the haves tips. Non-commit objects
// (tags, trees, blobs) are marked as seen so the tree walk skips them.
// Missing objects (ErrObjectNotFound) are tolerated since the remote
// may advertise refs we don't have locally.
func (w *objectWalk) seedHaves(haves []plumbing.Hash) error {
	for i := 0; i < len(haves); i++ {
		h := haves[i]
		if _, ok := w.havesSeen[h]; ok {
			continue
		}
		if _, ok := w.seen[h]; ok {
			continue
		}

		o, err := w.s.EncodedObject(plumbing.AnyObject, h)
		if err != nil {
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				continue
			}
			return fmt.Errorf("getting haves object %s: %w", h, err)
		}

		switch o.Type() {
		case plumbing.CommitObject:
			c, err := object.DecodeCommit(w.s, o)
			if err != nil {
				return fmt.Errorf("decoding haves commit %s: %w", h, err)
			}
			w.havesSeen[h] = struct{}{}
			insertSorted(&w.havesQueue, c)
			if t, err := c.Tree(); err == nil {
				markTreeSeen(w.s, t, w.seen)
			}
		case plumbing.TagObject:
			tag, err := object.DecodeTag(w.s, o)
			if err != nil {
				return fmt.Errorf("decoding haves tag %s: %w", h, err)
			}
			w.seen[tag.Hash] = plumbing.TagObject
			haves = append(haves, tag.Target)
		case plumbing.TreeObject:
			if t, err := object.GetTree(w.s, h); err == nil {
				markTreeSeen(w.s, t, w.seen)
			}
		case plumbing.BlobObject:
			w.seen[h] = plumbing.BlobObject
		}
	}
	return nil
}

// Paint flags for the commit walk. A commit reachable from both
// sides is a boundary; once all queue entries have both flags
// the walk can stop.
const (
	wantPaint uint8 = 1 << iota
	havePaint
)

// walk identifies new commits and collects their tree objects.
func (w *objectWalk) walk() error {
	// Fast path: no haves means we need all reachable objects.
	if len(w.havesQueue) == 0 {
		return w.walkFull()
	}

	if w.preferred != nil {
		w.baseTree = w.havesQueue[0].TreeHash
	}

	// Phase 1: merge wants and haves into a single priority queue
	// sorted by committer time. Each commit carries paint flags that
	// propagate to parents. A commit painted from both sides is a
	// boundary. The walk stops when all queue entries are boundaries
	// (all stale), so only the overlap region is traversed.
	q := newPaintQueue()

	for _, c := range w.wantsQueue {
		q.paint(c.Hash, wantPaint)
		q.push(c)
	}
	for _, c := range w.havesQueue {
		q.paint(c.Hash, havePaint)
		q.push(c)
	}
	w.wantsQueue = nil
	w.havesQueue = nil

	var newCommits []*object.Commit
	var missing []missingParent

	// Once every queued entry is stale, no new commits can be
	// discovered.
	for q.active > 0 {
		lc, f := q.pop()

		// Want-only commit — tentatively new.
		if f == wantPaint {
			newCommits = append(newCommits, lc)
		}

		// Propagate this commit's flags to parents.
		if _, shallow := w.shallows[lc.Hash]; !shallow {
			if err := w.propagate(q, &missing, lc, f); err != nil {
				return err
			}
		}
	}

	// Validate recorded missing parents now that all paint has settled.
	// A missing parent is tolerable only when its child has been painted
	// by haves (either directly, as a haves tip or ancestor, or via
	// later propagation that set havePaint on flags[child] before the
	// walk terminated). Otherwise the want side references history we
	// cannot traverse — match Git's behavior and error.
	for _, mp := range missing {
		if q.flags[mp.child]&havePaint != 0 {
			continue
		}
		return fmt.Errorf("commit %s has missing parent %s", mp.child, mp.hash)
	}

	// Phase 2: drop new commits that were painted by haves after being
	// added. Then, like Git's mark_edges_uninteresting, mark the trees
	// of all edge parents (parents of new commits painted by haves) as
	// seen before collecting any new tree, so that objects moved or
	// copied from them are not sent. Shallow commits have no parents
	// here, as with Git's grafts.
	newCommits = slices.DeleteFunc(newCommits, func(c *object.Commit) bool {
		return q.flags[c.Hash]&havePaint != 0
	})
	for _, lc := range newCommits {
		if _, shallow := w.shallows[lc.Hash]; shallow {
			continue
		}
		for _, ph := range lc.ParentHashes {
			if q.flags[ph]&havePaint == 0 {
				continue
			}
			if err := w.markEdgeTreeSeen(ph); err != nil {
				return err
			}
		}
	}
	for _, lc := range newCommits {
		if err := w.collectCommit(lc); err != nil {
			return err
		}
	}
	return nil
}

// markEdgeTreeSeen marks the tree of edge parent h as seen. A missing
// edge parent is tolerated, as it may be beyond the haves boundary, but
// the root tree of one that is present must be readable.
func (w *objectWalk) markEdgeTreeSeen(h plumbing.Hash) error {
	c, err := object.GetCommit(w.s, h)
	if err != nil {
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			return nil
		}
		return fmt.Errorf("getting parent commit %s: %w", h, err)
	}
	if _, ok := w.seen[c.TreeHash]; ok {
		return nil // shared with an edge already marked
	}
	t, err := c.Tree()
	if err != nil {
		return fmt.Errorf("getting parent tree for %s: %w", h, err)
	}
	markTreeSeen(w.s, t, w.seen)
	return nil
}

// missingParent records a parent commit that could not be loaded during
// the painted walk, along with the child from which it was reached.
// Validation is deferred until the walk completes so that havePaint
// propagation from later iterations can mark the child (and its missing
// parent) as behind the haves boundary.
type missingParent struct {
	hash  plumbing.Hash
	child plumbing.Hash
}

// propagate adds the given flags to each parent commit. Parents that
// already have all the flags are skipped. Missing parents are not
// treated as fatal here; they are recorded and validated after the
// walk, where we can tell whether the child was eventually painted by
// haves (in which case the missing parent is behind the haves boundary
// and tolerable, matching Git's behavior).
func (w *objectWalk) propagate(q *paintQueue, missing *[]missingParent, lc *object.Commit, f uint8) error {
	for _, ph := range lc.ParentHashes {
		if !q.paint(ph, f) {
			continue // parent already has all our flags
		}

		pc, err := object.GetCommit(w.s, ph)
		if err != nil {
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				*missing = append(*missing, missingParent{hash: ph, child: lc.Hash})
				continue
			}
			return fmt.Errorf("getting parent commit %s: %w", ph, err)
		}
		q.push(pc)
	}
	return nil
}

// paintQueue is the priority queue of the painted commit walk. It holds
// the paint flags of every commit reached so far and counts the queued
// entries that are not yet stale, so the walk can tell when to stop
// without rescanning the queue. A commit may be queued more than once,
// and its flags may change while it is queued.
type paintQueue struct {
	commits []*object.Commit
	flags   map[plumbing.Hash]uint8
	// queued is the number of entries in commits for each hash.
	queued map[plumbing.Hash]int
	// active is the number of entries in commits whose commit is not
	// stale.
	active int
}

func newPaintQueue() *paintQueue {
	return &paintQueue{
		flags:  make(map[plumbing.Hash]uint8),
		queued: make(map[plumbing.Hash]int),
	}
}

// stale reports whether f marks a commit reachable from both wants and
// haves.
func stale(f uint8) bool {
	return f&(wantPaint|havePaint) == wantPaint|havePaint
}

// paint adds f to the flags of h and reports whether they changed.
func (q *paintQueue) paint(h plumbing.Hash, f uint8) bool {
	old := q.flags[h]
	if old|f == old {
		return false
	}
	q.flags[h] = old | f
	if !stale(old) && stale(old|f) {
		q.active -= q.queued[h]
	}
	return true
}

// push queues c, ordered by committer time.
func (q *paintQueue) push(c *object.Commit) {
	insertSorted(&q.commits, c)
	q.queued[c.Hash]++
	if !stale(q.flags[c.Hash]) {
		q.active++
	}
}

// pop removes the newest commit from the queue and returns it with its
// current flags.
func (q *paintQueue) pop() (*object.Commit, uint8) {
	c := q.commits[0]
	q.commits = q.commits[1:]
	if q.queued[c.Hash]--; q.queued[c.Hash] == 0 {
		delete(q.queued, c.Hash)
	}
	f := q.flags[c.Hash]
	if !stale(f) {
		q.active--
	}
	return c, f
}

// walkFull is the fast path when there are no haves. It walks every
// commit reachable from the wants and collects all of their trees and
// blobs, without painting.
func (w *objectWalk) walkFull() error {
	for len(w.wantsQueue) > 0 {
		lc := w.wantsQueue[0]
		w.wantsQueue = w.wantsQueue[1:]

		if _, ok := w.seen[lc.Hash]; ok {
			continue
		}
		if err := w.collectCommit(lc); err != nil {
			return err
		}
		if w.pending != nil && len(w.pending) == 0 {
			return nil
		}

		if _, ok := w.shallows[lc.Hash]; ok {
			continue
		}

		for _, ph := range lc.ParentHashes {
			if _, ok := w.wantsSeen[ph]; ok {
				continue
			}
			w.wantsSeen[ph] = struct{}{}
			pc, err := object.GetCommit(w.s, ph)
			if err != nil {
				return fmt.Errorf("getting parent commit %s: %w", ph, err)
			}
			insertSorted(&w.wantsQueue, pc)
		}
	}
	return nil
}

// collectCommit adds lc and every tree and blob reachable from it that
// is not already seen and not omitted by the filter to the result.
func (w *objectWalk) collectCommit(lc *object.Commit) error {
	if _, ok := w.seen[lc.Hash]; !ok {
		w.seen[lc.Hash] = plumbing.CommitObject
		if _, given := w.given[lc.Hash]; !w.filter.OmitCommits || given {
			w.record(lc.Hash)
		}
	}

	if w.filter.skipsTrees() || w.pending != nil && len(w.pending) == 0 {
		return nil
	}

	tree, err := lc.Tree()
	if err != nil {
		return fmt.Errorf("getting tree for %s: %w", lc.Hash, err)
	}

	if !w.baseTree.IsZero() && len(w.preferred) < maxPreferredBases {
		w.preferred[tree.Hash] = w.baseTree
	}
	if err := w.collectTree(tree, false, 0); err != nil {
		return fmt.Errorf("collecting tree objects for %s: %w", lc.Hash, err)
	}

	return nil
}

// insertSorted inserts a commit into a slice sorted by committer time
// descending (newest first).
func insertSorted(q *[]*object.Commit, c *object.Commit) {
	i := sort.Search(len(*q), func(i int) bool {
		return (*q)[i].Committer.When.Before(c.Committer.When)
	})
	*q = append(*q, nil)
	copy((*q)[i+1:], (*q)[i:])
	(*q)[i] = c
}

// collectTree recursively walks a tree, adding all unseen tree and blob
// hashes the filter does not omit to result. A given tree, a want, is
// added whatever the filter says, but its contents are filtered. Git does not
// count a user-given tree toward the depth of its entries.
func (w *objectWalk) collectTree(t *object.Tree, given bool, depth uint64) error {
	if typ, ok := w.seen[t.Hash]; ok {
		if depth >= w.seenAtDepth[t.Hash] {
			return checkSeenType(t.Hash, typ, plumbing.TreeObject)
		}
	} else {
		w.seen[t.Hash] = plumbing.TreeObject
		if given || !w.filter.OmitTrees {
			w.record(t.Hash)
		}
	}
	if w.seenAtDepth != nil {
		w.seenAtDepth[t.Hash] = depth
	}
	if !given {
		depth++
	}
	if w.filter.TreeDepth > 0 && depth >= w.filter.TreeDepth {
		// In a combine, a blob or type subfilter marks even the entries
		// skipped by the depth subfilter as seen (Git's process_subfilter).
		if w.seenAtDepth == nil {
			markTreeEntriesSeen(w.s, t, w.seen)
		}
		return nil
	}

	var base *object.Tree
	if h, ok := w.preferred[t.Hash]; ok && len(w.preferred) < maxPreferredBases {
		base, _ = object.GetTree(w.s, h)
	}
	for _, e := range t.Entries {
		if w.pending != nil && len(w.pending) == 0 {
			return nil
		}
		if e.Mode == filemode.Submodule {
			continue
		}
		typ := entryType(e.Mode)
		if seenTyp, ok := w.seen[e.Hash]; ok {
			if err := checkSeenType(e.Hash, seenTyp, typ); err != nil {
				return err
			}
			if typ != plumbing.TreeObject || depth >= w.seenAtDepth[e.Hash] {
				continue
			}
		}
		if base != nil && len(w.preferred) < maxPreferredBases {
			if old, err := base.FindEntry(e.Name); err == nil && entryType(old.Mode) == typ {
				w.preferred[e.Hash] = old.Hash
			}
		}
		if typ == plumbing.TreeObject {
			// Git marks entries of a given tree NOT_USER_GIVEN even
			// when the filter skips their contents (list-objects.c).
			if w.filter.skipsTrees() {
				w.seen[e.Hash] = typ
				continue
			}
			sub, err := object.GetTree(w.s, e.Hash)
			if err != nil {
				return fmt.Errorf("getting subtree %s: %w", e.Hash, err)
			}
			if err := w.collectTree(sub, false, depth); err != nil {
				return err
			}
			continue
		}
		w.seen[e.Hash] = plumbing.BlobObject
		show, err := w.showBlob(e.Hash)
		if err != nil {
			return err
		}
		if show {
			w.record(e.Hash)
		}
	}
	return nil
}

// showBlob reports whether the filter keeps blob h, which is not a want.
func (w *objectWalk) showBlob(h plumbing.Hash) (bool, error) {
	if w.filter.OmitBlobs {
		return false, nil
	}
	if w.filter.BlobLimit <= 0 {
		return true, nil
	}
	size, err := w.s.EncodedObjectSize(h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting size of blob %s: %w", h, err)
	}
	return size < w.filter.BlobLimit, nil
}

// markTreeSeen adds t and every tree and blob below it to seen, without
// adding them to result. It excludes the objects reachable from haves
// tips and edge parents. As Git's mark_tree_uninteresting does for edge
// parents, a subtree that cannot be read is still marked by hash, but
// not descended into, so it is neither read nor sent when a want
// references it. An object already seen as another type keeps that
// type, so collectTree reports the conflict if a want uses it.
func markTreeSeen(s storer.EncodedObjectStorer, t *object.Tree, seen map[plumbing.Hash]plumbing.ObjectType) {
	if _, ok := seen[t.Hash]; ok {
		return
	}
	seen[t.Hash] = plumbing.TreeObject
	markTreeEntriesSeen(s, t, seen)
}

func markTreeEntriesSeen(s storer.EncodedObjectStorer, t *object.Tree, seen map[plumbing.Hash]plumbing.ObjectType) {
	for _, e := range t.Entries {
		if e.Mode == filemode.Submodule {
			continue
		}
		if _, ok := seen[e.Hash]; ok {
			continue
		}
		typ := entryType(e.Mode)
		if typ == plumbing.TreeObject {
			sub, err := object.GetTree(s, e.Hash)
			if err != nil {
				seen[e.Hash] = plumbing.TreeObject
				continue
			}
			markTreeSeen(s, sub, seen)
		} else {
			seen[e.Hash] = plumbing.BlobObject
		}
	}
}

// entryType returns the object type a tree entry with mode m refers to.
// Submodule entries refer to commits in another repository and are
// skipped by the callers.
func entryType(m filemode.FileMode) plumbing.ObjectType {
	if m == filemode.Dir {
		return plumbing.TreeObject
	}
	return plumbing.BlobObject
}

// checkSeenType returns an error when h, seen as type seen, is used as
// type used.
func checkSeenType(h plumbing.Hash, seen, used plumbing.ObjectType) error {
	if seen == used {
		return nil
	}
	return fmt.Errorf("%w: %s is used as both a %s and a %s", plumbing.ErrInvalidType, h, seen, used)
}
