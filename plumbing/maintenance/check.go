// Package maintenance checks and repacks standalone bare Git directories.
// Callers provide repository-level exclusion; Check uses read-only access.
package maintenance

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/format/objfile"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

var (
	ErrNotBare = errors.New("not a bare Git repository")
	ErrDamaged = errors.New("damaged Git repository")
)

type inventory struct {
	graph
	dir    string
	store  *filesystem.Storage
	format config.ObjectFormat
	packs  []string
	roots  []*node
	cutoff time.Time
}

func open(dir string) (*inventory, error) {
	s := filesystem.NewStorageWithOptions(osfs.New(dir), nil, filesystem.Options{UseInMemoryIdx: true, LargeObjectThreshold: 1 << 20})
	cfg, err := s.Config()
	if err != nil || cfg.Core.Worktree != "" {
		s.Close()
		return nil, ErrNotBare
	}
	switch strings.ToLower(cfg.Raw.Section("core").Option("bare")) {
	case "true", "yes", "on", "1":
	case "":
		if filepath.Base(dir) == ".git" {
			s.Close()
			return nil, ErrNotBare
		}
	default:
		s.Close()
		return nil, ErrNotBare
	}
	for _, p := range []string{"objects", "refs", "HEAD"} {
		if st, err := os.Stat(filepath.Join(dir, p)); err != nil || st.IsDir() != (p != "HEAD") {
			s.Close()
			return nil, errors.Join(ErrNotBare, err)
		}
	}
	format := cfg.Extensions.ObjectFormat
	if format == "" {
		format = config.SHA1
	}
	if format != config.SHA1 && format != config.SHA256 {
		s.Close()
		return nil, config.ErrInvalidObjectFormat
	}
	return &inventory{dir: dir, store: s, format: format, graph: graph{objects: make(map[plumbing.Hash]*node)}}, nil
}

// Check verifies every object and the connectivity of refs and reflogs.
// Warnings (e.g. zero-padded modes) never make a repository damaged.
func Check(ctx context.Context, dir string, warn func(plumbing.Hash, string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	inv, err := open(dir)
	if err != nil {
		return err
	}
	defer inv.store.Close()
	inv.check, inv.warn = true, warn
	err = inv.scan(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var pathErr *os.PathError
	if err == nil || errors.As(err, &pathErr) && !os.IsNotExist(err) {
		return err
	}
	return errors.Join(ErrDamaged, err)
}

func (inv *inventory) scan(ctx context.Context) error {
	packdir := filepath.Join(inv.dir, "objects", "pack")
	files, err := os.ReadDir(packdir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, f := range files {
		name, ok := strings.CutSuffix(f.Name(), ".pack")
		if !ok || strings.HasPrefix(name, ".") || !f.Type().IsRegular() {
			continue
		}
		stem := filepath.Join(packdir, name)
		idx, err := os.Lstat(stem + ".idx")
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !idx.Mode().IsRegular() {
			continue
		}
		info, err := f.Info()
		if err != nil {
			return err
		}
		if err = inv.pack(ctx, stem, info.ModTime()); err != nil {
			return err
		}
	}
	if err = inv.store.ForEachObjectHash(func(h plumbing.Hash) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return inv.loose(h)
	}); err != nil {
		return err
	}
	if err = inv.checkMetadata(inv.store); err != nil {
		return err
	}
	if err = inv.references(ctx); err != nil {
		return err
	}
	for _, n := range inv.objects {
		if n.kind != 0 && n.want != 0 && n.kind != n.want {
			return errFormat
		}
	}
	for len(inv.roots) > 0 {
		n := inv.roots[len(inv.roots)-1]
		inv.roots = inv.roots[:len(inv.roots)-1]
		if n.live {
			continue
		}
		if n.kind == 0 {
			return plumbing.ErrObjectNotFound
		}
		n.live = true
		inv.roots = append(inv.roots, n.children...)
	}
	return ctx.Err()
}

func (inv *inventory) pack(ctx context.Context, stem string, mtime time.Time) error {
	ix, err := os.Open(stem + ".idx")
	if err != nil {
		return err
	}
	defer ix.Close()
	idx := idxfile.NewMemoryIndex(inv.format.Size())
	h, err := hash.FromObjectFormat(inv.format)
	if err != nil {
		return err
	}
	if err = idxfile.NewDecoder(ix, h).Decode(idx); err != nil {
		return err
	}
	f, err := os.Open(stem + ".pack")
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = os.Stat(stem + ".keep")
	keep := err == nil
	if !keep && !os.IsNotExist(err) {
		return err
	}
	if !keep {
		inv.packs = append(inv.packs, stem)
	}
	recent := !inv.cutoff.IsZero() && !mtime.Before(inv.cutoff)
	return packfile.Verify(ctx, f, idx, inv.format, func(id plumbing.Hash, t plumbing.ObjectType, data []byte) error {
		if keep || recent {
			n := inv.get(id)
			n.kept = n.kept || keep
			if !inv.cutoff.IsZero() {
				inv.roots = append(inv.roots, n)
			}
		}
		if err := inv.add(id, t, data); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		return nil
	})
}

func (inv *inventory) loose(id plumbing.Hash) error {
	s := id.String()
	f, err := os.Open(filepath.Join(inv.dir, "objects", s[:2], s[2:]))
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := objfile.NewReader(f, inv.format)
	if err != nil {
		return err
	}
	defer r.Close()
	t, _, err := r.Header()
	if err != nil {
		return err
	}
	var data []byte
	if t == plumbing.BlobObject {
		_, err = io.Copy(io.Discard, r)
	} else {
		data, err = io.ReadAll(r)
	}
	if err != nil {
		return err
	}
	if r.Hash() != id {
		return errFormat
	}
	if err = inv.add(id, t, data); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	if !inv.cutoff.IsZero() {
		st, err := f.Stat()
		if err != nil {
			return err
		}
		n := inv.get(id)
		n.loose = true
		if !st.ModTime().Before(inv.cutoff) {
			n.recent = true
			// A recent unreachable object may reference much older objects.
			inv.roots = append(inv.roots, n.children...)
		}
	}
	return nil
}

func (inv *inventory) references(ctx context.Context) error {
	refs, err := inv.store.IterReferences()
	if err != nil {
		return err
	}
	err = refs.ForEach(func(ref *plumbing.Reference) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := ref.Name()
		if name != plumbing.HEAD && name.Validate() != nil {
			return plumbing.ErrInvalidReferenceName
		}
		if ref.Type() == plumbing.SymbolicReference {
			if ref.Target().Validate() != nil || name == plumbing.HEAD && !ref.Target().IsBranch() {
				return plumbing.ErrInvalidReferenceName
			}
			return nil // Includes unborn HEAD; the target itself is enumerated.
		}
		n := inv.get(ref.Hash())
		if (name.IsBranch() || name == plumbing.HEAD) && n.kind != plumbing.CommitObject {
			return errFormat
		}
		inv.roots = append(inv.roots, n)
		return nil
	})
	if err != nil {
		return err
	}
	root := filepath.Join(inv.dir, "logs")
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == root && os.IsNotExist(err) {
			return nil
		}
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".lock") {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			if err = ctx.Err(); err != nil {
				return err
			}
			fields := strings.SplitN(scanner.Text(), " ", 3)
			if len(fields) != 3 {
				return errFormat
			}
			for _, s := range fields[:2] {
				h, ok := plumbing.FromHex(s)
				if !ok || h.Size() != inv.format.Size() {
					return errFormat
				}
				if !h.IsZero() {
					inv.roots = append(inv.roots, inv.get(h))
				}
			}
		}
		return scanner.Err()
	})
}
