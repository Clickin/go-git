package dotgit

import (
	"errors"
	"io"
	"os"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// lockRef holds a name without replacing its contents on unlock.
func (d *DotGit) lockRef(name string) (func(*error), error) {
	path := name + refLockSuffix
	f, err := d.fs.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return nil, err
	}
	return func(err *error) {
		ioutil.CheckClose(f, err)
		if removeErr := d.fs.Remove(path); *err == nil {
			*err = removeErr
		}
	}, nil
}

// withRefFile publishes the temporary file by rename if edit returns true.
func (d *DotGit) withRefFile(name, suffix string, edit func(billy.File) (bool, error)) (err error) {
	path := name + suffix
	f, err := d.fs.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	publish, err := edit(f)
	ioutil.CheckClose(f, &err)
	if publish && err == nil {
		// After rename another writer may already own the lock path.
		if err = d.fs.Rename(path, name); err == nil {
			return nil
		}
	}
	if removeErr := d.fs.Remove(path); err == nil {
		err = removeErr
	}
	return err
}

func (d *DotGit) setRef(fileName, content string, old *plumbing.Reference) error {
	return d.withRefFile(fileName, refLockSuffix, func(f billy.File) (bool, error) {
		if old != nil {
			current, err := d.Ref(plumbing.ReferenceName(fileName))
			if err != nil && !errors.Is(err, plumbing.ErrReferenceNotFound) {
				return false, err
			}
			// A zero old value means "absent" (git) or a stored zero hash (go-git callers).
			create := old.Type() == plumbing.HashReference && old.Hash().IsZero()
			unchanged := current != nil && *current == *old
			if old.Name().String() != fileName || !(unchanged || create && current == nil) {
				return false, storage.ErrReferenceHasChanged
			}
		}
		_, err := io.WriteString(f, content)
		return true, err
	})
}
