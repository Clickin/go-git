package dotgit

import (
	"errors"
	"io"
	"os"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"
)

// Never unlink the temporary file after a successful
// rename: another writer may already own the same lock name.
func (d *DotGit) withRefFile(name, suffix string, edit func(billy.File) (bool, error)) (err error) {
	path := name + suffix
	f, err := d.fs.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	publish, err := edit(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if publish && err == nil {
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
			create := old.Type() == plumbing.HashReference && old.Hash().IsZero()
			if old.Name().String() != fileName || create != (current == nil) || (current != nil && *current != *old) {
				return false, storage.ErrReferenceHasChanged
			}
		}
		_, err := io.WriteString(f, content)
		return true, err
	})
}
