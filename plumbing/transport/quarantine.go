package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/revfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// ReceiveQuarantine requires an exclusive repository gate, including during
// recovery. Dir is an empty, private sibling of the bare GitDir. The caller
// removes Dir after Recover succeeds. Hooks read Dir/objects with GitDir/objects
// as an alternate.
type ReceiveQuarantine struct {
	Dir, GitDir                                               string
	Fsck, DenyNonFastForwards, DenyDeleteCurrent, DenyDeletes bool
}

type incomingStorage struct {
	storage.Storer
	objects *filesystem.Storage
	ctx     context.Context
}

func (s *incomingStorage) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	o, err := s.objects.EncodedObject(t, h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return s.Storer.EncodedObject(t, h)
	}
	return o, err
}
func (s *incomingStorage) EncodedObjectType(h plumbing.Hash) (plumbing.ObjectType, error) {
	t, err := s.objects.EncodedObjectType(h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return storer.EncodedObjectType(s.Storer, h)
	}
	return t, err
}
func (s *incomingStorage) HasEncodedObject(h plumbing.Hash) error {
	err := s.objects.HasEncodedObject(h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return s.Storer.HasEncodedObject(h)
	}
	return err
}
func (s *incomingStorage) EncodedObjectSize(h plumbing.Hash) (int64, error) {
	n, err := s.objects.EncodedObjectSize(h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return s.Storer.EncodedObjectSize(h)
	}
	return n, err
}
func (s *incomingStorage) SetEncodedObject(o plumbing.EncodedObject) (plumbing.Hash, error) {
	return s.objects.SetEncodedObject(o)
}

func (s *incomingStorage) RawObjectWriter(t plumbing.ObjectType, n int64) (io.WriteCloser, error) {
	return s.objects.RawObjectWriter(t, n)
}
func (s *incomingStorage) CheckAndRemoveReference(old *plumbing.Reference) error {
	return storage.CheckAndRemoveReference(s.Storer, old)
}

func (q *ReceiveQuarantine) unpack(ctx context.Context, st storage.Storer, r io.Reader) (*incomingStorage, *idxfile.MemoryIndex, error) {
	format, err := repositoryObjectFormat(st)
	if err != nil {
		return nil, nil, err
	}
	packDir := filepath.Join(q.Dir, "objects", "pack")
	if err = os.MkdirAll(packDir, 0700); err != nil {
		return nil, nil, err
	}
	open := func(dir string) *incomingStorage {
		objects := filesystem.NewStorageWithOptions(osfs.New(dir), cache.NewObjectLRU(4*cache.MiByte), filesystem.Options{ObjectFormat: format, LargeObjectThreshold: 1 << 20, UseInMemoryIdx: true})
		return &incomingStorage{st, objects, ctx}
	}
	if r == nil {
		return open(q.Dir), nil, nil
	}
	tmp := filepath.Join(q.Dir, "incoming")
	f, err := os.Create(tmp)
	if err != nil {
		return nil, nil, err
	}
	scratch := open(filepath.Join(q.Dir, "scratch"))
	sum, idx, err := packfile.IndexIncoming(r, f, scratch, format)
	if err = errors.Join(err, f.Close(), scratch.objects.Close()); err != nil {
		return nil, nil, err
	}
	n, err := idx.Count()
	if err != nil {
		return nil, nil, err
	}
	if n > 0 {
		base := filepath.Join(packDir, "pack-"+sum.String())
		if err = os.Rename(tmp, base+".pack"); err != nil {
			return nil, nil, err
		}
		h, err := hash.FromObjectFormat(format)
		if err != nil {
			return nil, nil, err
		}
		rev, err := os.Create(base + ".rev")
		if err != nil {
			return nil, nil, err
		}
		if err = errors.Join(revfile.Encode(rev, h, idx), rev.Close()); err != nil {
			return nil, nil, err
		}
		h.Reset()
		file, err := os.Create(base + ".idx")
		if err != nil {
			return nil, nil, err
		}
		if err = errors.Join(idxfile.Encode(file, h, idx), file.Close()); err != nil {
			return nil, nil, err
		}
	}
	return open(q.Dir), idx, nil
}

func (q *ReceiveQuarantine) finish(st storage.Storer, status map[plumbing.ReferenceName]error) error {
	for _, err := range status {
		if err == nil {
			if err = q.migrate(false); err != nil {
				return err
			}
			if disk, ok := st.(*filesystem.Storage); ok {
				if err = disk.Reindex(); err != nil {
					return err
				}
			}
			return os.Remove(filepath.Join(q.Dir, "undo"))
		}
	}
	return q.Recover(st)
}

type undoRef struct {
	Name     plumbing.ReferenceName
	Old, New string
}

// Persist the compare-and-swap pairs before the first ref rename. A hard
// link lets recovery distinguish this push's pack from a pre-existing one.
func (q *ReceiveQuarantine) prepare(st storage.Storer, commands []*packp.Command) error {
	var refs []undoRef
	for _, cmd := range commands {
		ref, err := st.Reference(cmd.Name)
		missing := errors.Is(err, plumbing.ErrReferenceNotFound)
		if err != nil && !missing {
			return err
		}
		if missing && cmd.Old.IsZero() || !missing && ref.Type() == plumbing.HashReference && ref.Hash() == cmd.Old {
			refs = append(refs, undoRef{cmd.Name, cmd.Old.String(), cmd.New.String()})
		}
	}
	data, err := json.Marshal(refs)
	if err != nil {
		return err
	}
	tmp := filepath.Join(q.Dir, "pending")
	if err = os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(q.Dir, "undo"))
}

func (q *ReceiveQuarantine) migrate(rollback bool) error {
	root := filepath.Join(q.Dir, "objects")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		// A repository hook may also have written loose objects.
		if !dir.IsDir() || dir.Name() != "pack" && len(dir.Name()) != 2 {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, dir.Name()))
		if err != nil {
			return err
		}
		// The index makes a pack visible: publish it last and retire it first.
		order := []string{".pack", ".rev", ".idx"}
		if dir.Name() == "pack" {
			if rollback {
				slices.Reverse(order)
			}
			slices.SortStableFunc(files, func(a, b os.DirEntry) int {
				return slices.Index(order, filepath.Ext(a.Name())) - slices.Index(order, filepath.Ext(b.Name()))
			})
		}
		for _, file := range files {
			if dir.Name() == "pack" {
				if !slices.Contains(order, filepath.Ext(file.Name())) {
					continue
				}
			} else if !plumbing.IsHash(dir.Name() + file.Name()) {
				continue
			}
			if !file.Type().IsRegular() {
				return errors.New("invalid quarantine file")
			}
			name := filepath.Join("objects", dir.Name(), file.Name())
			if err = q.linkObject(name, rollback); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *ReceiveQuarantine) linkObject(name string, rollback bool) error {
	from, to := filepath.Join(q.Dir, name), filepath.Join(q.GitDir, name)
	if !rollback {
		if err := os.MkdirAll(filepath.Dir(to), 0755); err != nil {
			return err
		}
		if err := os.Link(from, to); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		return nil
	}
	a, err := os.Stat(from)
	if err != nil {
		return err
	}
	b, err := os.Stat(to)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if os.SameFile(a, b) {
		return os.Remove(to)
	}
	return nil
}

// Recover rolls back an interrupted publication. It is idempotent and runs
// before any readers or journal reconciliation are allowed into the repo.
func (q *ReceiveQuarantine) Recover(st storage.Storer) error {
	path := filepath.Join(q.Dir, "undo")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var refs []undoRef
	if err = json.Unmarshal(data, &refs); err != nil {
		return err
	}
	for i := len(refs) - 1; i >= 0; i-- {
		c := refs[i]
		if checkRefname(c.Name) != nil || !plumbing.IsHash(c.Old) || !plumbing.IsHash(c.New) {
			return errors.New("invalid receive recovery record")
		}
		old, next := plumbing.NewHash(c.Old), plumbing.NewHash(c.New)
		ref, err := st.Reference(c.Name)
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			ref = plumbing.NewHashReference(c.Name, plumbing.ZeroHash)
		} else if err != nil {
			return err
		}
		if ref.Hash() == old || ref.Hash().IsZero() && old.IsZero() {
			continue
		}
		if ref.Hash() != next && !(ref.Hash().IsZero() && next.IsZero()) {
			return storage.ErrReferenceHasChanged
		}
		if old.IsZero() {
			err = storage.CheckAndRemoveReference(st, ref)
		} else {
			err = st.CheckAndSetReference(plumbing.NewHashReference(c.Name, old), ref)
		}
		if err != nil {
			return err
		}
	}
	if err = q.migrate(true); err != nil {
		return err
	}
	return os.Remove(path)
}
