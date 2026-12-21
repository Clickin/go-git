package maintenance

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/revfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// Repack packs refs and reachable objects, protecting kept packs, reflogs
// and objects modified since cutoff. The caller must exclude other writers.
func Repack(ctx context.Context, dir string, cutoff time.Time) error {
	inv, err := open(dir)
	if err != nil {
		return err
	}
	defer inv.store.Close()
	stem, err := inv.repack(ctx, cutoff)
	if err != nil {
		return err
	}
	return inv.prune(ctx, stem)
}

func (inv *inventory) repack(ctx context.Context, cutoff time.Time) (string, error) {
	inv.cutoff = cutoff
	if cutoff.IsZero() {
		return "", errors.New("missing prune cutoff")
	}
	if err := inv.scan(ctx); err != nil {
		return "", err
	}
	if err := inv.store.PackRefs(); err != nil {
		return "", err
	}
	var ids []plumbing.Hash
	for id, n := range inv.objects {
		if n.live && !n.kept {
			ids = append(ids, id)
		}
	}
	return publish(ctx, inv.store, inv.dir, ids)
}

func (inv *inventory) prune(ctx context.Context, stem string) error {
	// A stale multi-pack index would advertise the packs being retired.
	if len(inv.packs) > 0 {
		midx := filepath.Join(inv.dir, "objects", "pack", "multi-pack-index")
		if err := os.Remove(midx); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, old := range inv.packs {
		if old == stem {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Stat(old + ".keep"); !os.IsNotExist(err) {
			if err != nil {
				return err
			}
			continue
		}
		// Retire the index first: a crash can leave an unindexed pack but
		// never an index advertising objects in a missing pack.
		for _, ext := range []string{".idx", ".rev", ".bitmap", ".mtimes", ".pack", ".promisor"} {
			if err := os.Remove(old + ext); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	for id, n := range inv.objects {
		if !n.loose || !n.live && n.recent {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !n.live {
			mtime, err := inv.store.LooseObjectTime(id)
			if err != nil {
				return err
			}
			if !mtime.Before(inv.cutoff) {
				continue
			}
		}
		if err := inv.store.DeleteLooseObject(id); err != nil {
			return err
		}
	}
	return nil
}

func publish(ctx context.Context, src *filesystem.Storage, dir string, ids []plumbing.Hash) (string, error) {
	if len(ids) == 0 {
		return "", nil
	}
	packdir := filepath.Join(dir, "objects", "pack")
	if err := os.MkdirAll(packdir, 0755); err != nil {
		return "", err
	}
	pack, err := os.CreateTemp(packdir, "tmp_pack_")
	if err != nil {
		return "", err
	}
	defer os.Remove(pack.Name())
	defer pack.Close()
	var index idxfile.Writer
	buf := bufio.NewWriterSize(pack, 128<<10)
	enc := packfile.NewEncoder(buf, src, false, packfile.WithIndex(&index))
	sum, err := enc.EncodeWithReuse(ctx, ids, 10, nil)
	if err != nil {
		return "", err
	}
	if err = buf.Flush(); err != nil {
		return "", err
	}
	idx, err := index.Index()
	if err != nil {
		return "", err
	}
	count, err := idx.Count()
	if err != nil || count != int64(len(ids)) {
		return "", errFormat
	}
	for _, id := range ids {
		if found, err := idx.Contains(id); err != nil || !found {
			return "", errFormat
		}
	}
	if err = packfile.Verify(ctx, pack, idx, sum.Format(), nil); err != nil {
		return "", err
	}
	stem := filepath.Join(packdir, "pack-"+sum.String())
	if _, err = os.Stat(stem + ".keep"); err == nil {
		return "", errors.New("refusing to replace kept pack")
	} else if !os.IsNotExist(err) {
		return "", err
	}
	// A canonical-looking name can belong to a different pack. Never
	// overwrite it during publication, even with the destination locked.
	if existing, err := os.Open(stem + ".pack"); err == nil {
		err = packfile.Verify(ctx, existing, idx, sum.Format(), nil)
		if err = errors.Join(err, existing.Close()); err != nil {
			return "", err
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	ix, err := os.CreateTemp(packdir, "tmp_idx_")
	if err != nil {
		return "", err
	}
	defer os.Remove(ix.Name())
	defer ix.Close()
	h, err := hash.FromObjectFormat(sum.Format())
	if err != nil {
		return "", err
	}
	buf.Reset(ix)
	if err = idxfile.Encode(buf, h, idx); err != nil {
		return "", err
	}
	if err = buf.Flush(); err != nil {
		return "", err
	}
	rev, err := os.CreateTemp(packdir, "tmp_rev_")
	if err != nil {
		return "", err
	}
	defer os.Remove(rev.Name())
	defer rev.Close()
	buf.Reset(rev)
	if err = revfile.Encode(buf, h, idx); err != nil {
		return "", err
	}
	if err = buf.Flush(); err != nil {
		return "", err
	}
	for _, f := range []*os.File{pack, rev, ix} {
		if err = f.Sync(); err != nil {
			return "", err
		}
		if err = f.Close(); err != nil {
			return "", err
		}
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if err = os.Rename(pack.Name(), stem+".pack"); err != nil {
		return "", err
	}
	if err = os.Rename(rev.Name(), stem+".rev"); err != nil {
		return "", err
	}
	if err = os.Rename(ix.Name(), stem+".idx"); err != nil {
		return "", err
	}
	d, err := os.Open(packdir)
	if err != nil {
		return "", err
	}
	defer d.Close()
	return stem, d.Sync()
}
