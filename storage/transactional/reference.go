package transactional

import (
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
)

// ReferenceStorage implements the storer.ReferenceStorage for the transactional package.
type ReferenceStorage struct {
	storer.ReferenceStorer
	temporal storer.ReferenceStorer

	// deleted holds the expected base reference, or nil for unconditional removal.
	deleted map[plumbing.ReferenceName]*plumbing.Reference
}

// NewReferenceStorage returns a new ReferenceStorer based on a base storer and
// a temporal storer.
func NewReferenceStorage(base, temporal storer.ReferenceStorer) *ReferenceStorage {
	return &ReferenceStorage{
		ReferenceStorer: base,
		temporal:        temporal,

		deleted: make(map[plumbing.ReferenceName]*plumbing.Reference),
	}
}

// SetReference honors the storer.ReferenceStorer interface.
func (r *ReferenceStorage) SetReference(ref *plumbing.Reference) error {
	delete(r.deleted, ref.Name())
	return r.temporal.SetReference(ref)
}

// CheckAndSetReference honors the storer.ReferenceStorer interface.
func (r *ReferenceStorage) CheckAndSetReference(ref, old *plumbing.Reference) error {
	if old == nil {
		return r.SetReference(ref)
	}

	tmp, err := r.temporal.Reference(old.Name())
	if err == plumbing.ErrReferenceNotFound {
		tmp, err = r.ReferenceStorer.Reference(old.Name())
	}

	if err != nil {
		return err
	}

	if tmp.Hash() != old.Hash() {
		return storage.ErrReferenceHasChanged
	}

	return r.SetReference(ref)
}

// Reference honors the storer.ReferenceStorer interface.
func (r ReferenceStorage) Reference(n plumbing.ReferenceName) (*plumbing.Reference, error) {
	if _, deleted := r.deleted[n]; deleted {
		return nil, plumbing.ErrReferenceNotFound
	}

	ref, err := r.temporal.Reference(n)
	if err == plumbing.ErrReferenceNotFound {
		return r.ReferenceStorer.Reference(n)
	}

	return ref, err
}

// IterReferences honors the storer.ReferenceStorer interface. It yields each
// name once, with the value Reference returns: the temporal reference over
// the base one, and none once removed. Errors from either storer are
// returned, so a reference one of them cannot read is not silently left out.
func (r ReferenceStorage) IterReferences() (storer.ReferenceIter, error) {
	var refs []*plumbing.Reference
	seen := make(map[plumbing.ReferenceName]bool)
	temporalIter, err := r.temporal.IterReferences()
	if err != nil {
		return nil, err
	}
	if err := temporalIter.ForEach(func(ref *plumbing.Reference) error {
		// RemoveReference records the removal before removing the temporal
		// reference, so a failed removal can leave one behind.
		if _, deleted := r.deleted[ref.Name()]; deleted {
			return nil
		}
		if !seen[ref.Name()] {
			seen[ref.Name()] = true
			refs = append(refs, ref)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	baseIter, err := r.ReferenceStorer.IterReferences()
	if err != nil {
		return nil, err
	}
	var base []*plumbing.Reference
	if err := baseIter.ForEach(func(ref *plumbing.Reference) error {
		_, deleted := r.deleted[ref.Name()]
		if !deleted && !seen[ref.Name()] {
			seen[ref.Name()] = true
			base = append(base, ref)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return storer.NewReferenceSliceIter(append(base, refs...)), nil
}

// CountLooseRefs honors the storer.ReferenceStorer interface.
func (r ReferenceStorage) CountLooseRefs() (int, error) {
	tc, err := r.temporal.CountLooseRefs()
	if err != nil {
		return -1, err
	}

	bc, err := r.ReferenceStorer.CountLooseRefs()
	if err != nil {
		return -1, err
	}

	return tc + bc, nil
}

// PackRefs honors the storer.ReferenceStorer interface.
func (r ReferenceStorage) PackRefs() error {
	return nil
}

// RemoveReference honors the storer.ReferenceStorer interface.
func (r ReferenceStorage) RemoveReference(n plumbing.ReferenceName) error {
	r.deleted[n] = nil
	return r.temporal.RemoveReference(n)
}

// CheckAndRemoveReference checks the visible reference and guards the base
// reference against changes between staging the deletion and committing it.
// Storers without conditional removal need external writer serialization.
func (r ReferenceStorage) CheckAndRemoveReference(old *plumbing.Reference) error {
	if old == nil {
		return plumbing.ErrReferenceNotFound
	}
	name := old.Name()
	if _, deleted := r.deleted[name]; deleted {
		return plumbing.ErrReferenceNotFound
	}

	base, err := r.ReferenceStorer.Reference(name)
	if err != nil && err != plumbing.ErrReferenceNotFound {
		return err
	}
	switch err := storage.CheckAndRemoveReference(r.temporal, old); err {
	case nil:
		if base == nil {
			return nil
		}
	case plumbing.ErrReferenceNotFound:
		if base == nil {
			return err
		}
		if *base != *old {
			return storage.ErrReferenceHasChanged
		}
	default:
		return err
	}
	r.deleted[name] = base
	return nil
}

// Commit it copies the reference information of the temporal storage into the
// base storage.
func (r ReferenceStorage) Commit() error {
	for name, old := range r.deleted {
		var err error
		if old != nil {
			err = storage.CheckAndRemoveReference(r.ReferenceStorer, old)
		} else {
			err = r.ReferenceStorer.RemoveReference(name)
		}
		if err != nil {
			return err
		}
	}

	iter, err := r.temporal.IterReferences()
	if err != nil {
		return err
	}

	return iter.ForEach(func(ref *plumbing.Reference) error {
		return r.ReferenceStorer.SetReference(ref)
	})
}
