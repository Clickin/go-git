package transport

import (
	"context"
	"errors"
	"strings"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/maintenance"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// FetchLocal copies explicit refspecs between locked OS-backed repositories.
// It neither follows tags nor writes FETCH_HEAD. Existing branches/tags may
// only be replaced with a forced refspec.
func FetchLocal(ctx context.Context, src, dst *filesystem.Storage, hide []string, specs ...config.RefSpec) error {
	view, err := uploadView(ctx, src, &UploadPackRequest{HideRefs: hide})
	if err != nil {
		return err
	}
	cfg, err := dst.Config()
	if err != nil {
		return err
	}
	check := cfg.Raw.Section("transfer").Option("fsckObjects")
	if fetch := cfg.Raw.Section("fetch"); fetch.HasOption("fsckObjects") {
		check = fetch.Option("fsckObjects")
	}
	var fsck bool
	switch strings.ToLower(check) {
	case "1", "true", "on", "yes":
		fsck = true
	case "0", "false", "off", "no", "":
	default:
		return errors.New("invalid fetch.fsckObjects")
	}
	type update struct{ next, old *plumbing.Reference }
	var updates []update
	var tips []plumbing.Hash
	for _, spec := range specs {
		if err = spec.Validate(); err != nil {
			return err
		}
		matched := false
		refs, err := view.IterReferences()
		if err != nil {
			return err
		}
		err = refs.ForEach(func(ref *plumbing.Reference) error {
			if !spec.Match(ref.Name()) {
				return nil
			}
			matched = true
			name := spec.Dst(ref.Name())
			if name.Validate() != nil || !strings.HasPrefix(name.String(), "refs/") {
				return plumbing.ErrInvalidReferenceName
			}
			if ref.Type() == plumbing.SymbolicReference {
				ref, err = storer.ResolveReference(view, ref.Name())
				if err != nil {
					return err
				}
			}
			id := ref.Hash()
			if id.Size() != cfg.Extensions.ObjectFormat.Size() {
				return errors.New("incompatible object format")
			}
			if name.IsBranch() {
				t, err := src.EncodedObjectType(id)
				if err != nil || t != plumbing.CommitObject {
					return plumbing.ErrInvalidType
				}
			}
			old, err := dst.Reference(name)
			if errors.Is(err, plumbing.ErrReferenceNotFound) {
				old = plumbing.NewHashReference(name, plumbing.ZeroID(id.Format()))
			} else if err != nil {
				return err
			} else if old.Type() != plumbing.HashReference || old.Hash() != id && !spec.IsForceUpdate() && (name.IsBranch() || name.IsTag()) {
				return errors.New("cannot overwrite local ref")
			}
			tips = append(tips, id)
			updates = append(updates, update{plumbing.NewHashReference(name, id), old})
			return ctx.Err()
		})
		if err != nil {
			return err
		}
		if !matched && !spec.IsWildcard() {
			return plumbing.ErrReferenceNotFound
		}
	}
	if err = maintenance.Copy(ctx, src, dst, tips, fsck); err != nil {
		return err
	}
	for _, u := range updates {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = dst.CheckAndSetReference(u.next, u.old); err != nil {
			return err
		}
	}
	return nil
}
