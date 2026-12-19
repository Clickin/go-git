// Package revwalk implements the built-in object walk for revlist and upload-pack.
package revwalk

import (
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// Filter omits objects from the result of Objects, as the --filter
// option of git rev-list does. The zero Filter omits nothing.
//
// Only objects the walk reaches are filtered. A want, and the target of a
// want that is a tag, is returned whatever the filter says, as git filters
// only objects the user did not give (list-objects-filter.c). So the walk
// never omits a tag: it reaches tags only as wants.
type Filter struct {
	// OmitCommits omits commits.
	OmitCommits bool
	// OmitTrees omits trees.
	OmitTrees bool
	// OmitBlobs omits blobs.
	OmitBlobs bool
	// BlobLimit, if positive, omits blobs of BlobLimit bytes or more. A
	// blob that is missing is returned, as git does, since its size
	// cannot be read.
	BlobLimit int64
	// TreeDepth, if positive, excludes trees and blobs at this depth or
	// deeper. The root is at zero; tree:0 uses OmitTrees and OmitBlobs.
	TreeDepth uint64
}

// skipsTrees reports whether f omits everything below a tree, so the walk
// need not read trees at all.
func (f Filter) skipsTrees() bool {
	return f.OmitTrees && f.OmitBlobs
}

// Objects walks wants excluding haves, stopping at shallows and the
// store's own shallow commits. It never delegates to a custom walker.
func Objects(s storer.EncodedObjectStorer, wants, haves, shallows []plumbing.Hash, filter Filter) ([]plumbing.Hash, error) {
	w, err := walkObjects(s, wants, haves, shallows, filter, nil)
	if err != nil {
		return nil, err
	}
	return w.result, nil
}

// RemoveReachable removes objects reachable from roots from pending. Stop as
// soon as all matches are found, respecting shallow boundaries and gitlinks.
func RemoveReachable(s storer.EncodedObjectStorer, roots []plumbing.Hash, pending map[plumbing.Hash]plumbing.ObjectType) error {
	w, err := newObjectWalk(s)
	if err != nil {
		return err
	}
	w.pending = pending
	if err := w.seedWants(roots); err != nil || len(pending) == 0 {
		return err
	}
	return w.walkFull()
}

// ObjectsWithBases also returns the common objects marked by an unfiltered
// walk, including the trees of edge commits. A filter omission is not proof
// of possession, so filtered fetches must not use this optimization.
func ObjectsWithBases(s storer.EncodedObjectStorer, wants, haves, shallows []plumbing.Hash, preferred map[plumbing.Hash]plumbing.Hash) ([]plumbing.Hash, map[plumbing.Hash]plumbing.ObjectType, error) {
	w, err := walkObjects(s, wants, haves, shallows, Filter{}, preferred)
	if err != nil {
		return nil, nil, err
	}
	for h := range w.havesSeen {
		w.seen[h] = plumbing.CommitObject
	}
	for _, h := range w.result {
		delete(w.seen, h)
	}
	return w.result, w.seen, nil
}

func walkObjects(s storer.EncodedObjectStorer, wants, haves, shallows []plumbing.Hash, filter Filter, preferred map[plumbing.Hash]plumbing.Hash) (*objectWalk, error) {
	w, err := newObjectWalk(s)
	if err != nil {
		return nil, err
	}
	w.filter = filter
	w.preferred = preferred
	// Only a pure depth filter can show an object on a later visit.
	if filter.TreeDepth > 0 && !filter.OmitCommits && !filter.OmitTrees && !filter.OmitBlobs && filter.BlobLimit == 0 {
		w.seenAtDepth = make(map[plumbing.Hash]uint64)
	}
	if filter.OmitCommits {
		w.given = make(map[plumbing.Hash]struct{})
	}
	for _, h := range shallows {
		w.shallows[h] = struct{}{}
	}
	if err := w.seedHaves(haves); err != nil {
		return nil, err
	}
	if err := w.seedWants(wants); err != nil {
		return nil, err
	}
	if err := w.walk(); err != nil {
		return nil, err
	}
	return w, nil
}
