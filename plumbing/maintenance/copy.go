package maintenance

import (
	"context"
	"errors"
	"io"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// Copy writes the missing closure of tips in one self-contained pack.
// Both stores must use local OS directories, with the destination locked.
func Copy(ctx context.Context, src, dst *filesystem.Storage, tips []plumbing.Hash, check bool) error {
	g := graph{objects: make(map[plumbing.Hash]*node), pending: append([]plumbing.Hash{}, tips...), check: check, strict: check}
	var ids []plumbing.Hash
	for len(g.pending) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		i := len(g.pending) - 1
		id := g.pending[i]
		g.pending = g.pending[:i]
		n := g.get(id)
		if n.kind != 0 {
			continue
		}
		t, err := dst.EncodedObjectType(id)
		if err == nil {
			n.kind = t
			continue
		}
		if !errors.Is(err, plumbing.ErrObjectNotFound) {
			return err
		}
		t, err = src.EncodedObjectType(id)
		if err != nil {
			return err
		}
		var data []byte
		if t != plumbing.BlobObject {
			o, err := src.EncodedObject(t, id)
			if err != nil {
				return err
			}
			r, err := o.Reader()
			if err != nil {
				return err
			}
			data, err = io.ReadAll(r)
			if err = errors.Join(err, r.Close()); err != nil {
				return err
			}
		}
		if err = g.add(id, t, data); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	for _, n := range g.objects {
		if n.want != 0 && n.kind != n.want {
			return errFormat
		}
	}
	if err := g.checkMetadata(src); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := publish(ctx, src, dst.Filesystem().Root(), ids); err != nil {
		return err
	}
	return dst.Reindex()
}
