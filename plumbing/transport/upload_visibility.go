package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/go-git/go-git/v6/internal/revwalk"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
)

// Filter both iteration and lookup: a visible symref must not bypass
// hideRefs. The same view feeds ls-refs, include-tag and deepen-not.
type uploadStorage struct {
	storage.Storer
	ctx            context.Context
	patterns       []string
	allowFilter    bool
	allowReachable bool
	receiveThin    bool
}

func uploadView(ctx context.Context, st storage.Storer, opts *UploadPackRequest) (storage.Storer, error) {
	cfg, err := st.Config()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("missing config")
	}
	view := &uploadStorage{Storer: st, ctx: ctx, allowFilter: opts.AllowFilter}
	if cfg.Raw != nil {
		for _, sec := range cfg.Raw.Sections {
			if sec.IsName("transfer") || sec.IsName("uploadpack") {
				view.patterns = append(view.patterns, sec.OptionAll("hideRefs")...)
			}
			if sec.IsName("uploadpack") && sec.HasOption("allowReachableSHA1InWant") {
				view.allowReachable, err = parseGitBool("uploadpack.allowReachableSHA1InWant", sec.Option("allowReachableSHA1InWant"))
				if err != nil {
					return nil, err
				}
			}
		}
	}
	view.patterns = append(view.patterns, opts.HideRefs...)
	if len(view.patterns) == 0 && !view.allowFilter && !view.allowReachable {
		return st, nil
	}
	return view, nil
}

func receiveView(ctx context.Context, st storage.Storer, opts *ReceivePackRequest) (*uploadStorage, int64, error) {
	cfg, err := st.Config()
	if err != nil {
		return nil, 0, err
	}
	if cfg == nil {
		return nil, 0, errors.New("missing config")
	}
	view := &uploadStorage{Storer: st, ctx: ctx, receiveThin: opts.Quarantine != nil}
	var maxInput uint64
	if cfg.Raw != nil {
		for _, sec := range cfg.Raw.Sections {
			if sec.IsName("transfer") || sec.IsName("receive") {
				view.patterns = append(view.patterns, sec.OptionAll("hideRefs")...)
			}
			if sec.IsName("receive") && sec.HasOption("maxInputSize") {
				maxInput, err = parseGitUlong("receive.maxInputSize", sec.Option("maxInputSize"))
				if err != nil {
					return nil, 0, err
				}
			}
		}
	}
	view.patterns = append(view.patterns, opts.HideRefs...)
	return view, int64(min(maxInput, math.MaxInt64)), nil
}

func (s *uploadStorage) visible(name plumbing.ReferenceName) bool {
	for i := len(s.patterns) - 1; i >= 0; i-- {
		p, show := strings.CutPrefix(s.patterns[i], "!")
		p = strings.TrimRight(strings.TrimPrefix(p, "^"), "/")
		if name.String() == p || strings.HasPrefix(name.String(), p+"/") {
			return show
		}
	}
	return true
}

func (s *uploadStorage) Reference(name plumbing.ReferenceName) (*plumbing.Reference, error) {
	if !advertisable(name) || !s.visible(name) {
		return nil, plumbing.ErrReferenceNotFound
	}
	return s.Storer.Reference(name)
}

func (s *uploadStorage) IterReferences() (storer.ReferenceIter, error) {
	it, err := s.Storer.IterReferences()
	if err != nil {
		return nil, err
	}
	return storer.NewReferenceFilteredIter(func(r *plumbing.Reference) bool { return s.visible(r.Name()) }, it), nil
}

func (s *uploadStorage) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	return s.Storer.EncodedObject(t, h)
}

func (s *uploadStorage) EncodedObjectType(h plumbing.Hash) (plumbing.ObjectType, error) {
	if err := s.ctx.Err(); err != nil {
		return plumbing.InvalidObject, err
	}
	return storer.EncodedObjectType(s.Storer, h)
}

func checkVisible(st storage.Storer, w io.Writer, wants []plumbing.Hash) error {
	s, ok := st.(*uploadStorage)
	if !ok || len(wants) == 0 || len(s.patterns) == 0 && !s.allowReachable {
		return nil
	}
	var adv packp.AdvRefs
	if err := addReferences(st, &adv, true); err != nil {
		return err
	}
	tips := make(map[plumbing.Hash]bool)
	var roots []plumbing.Hash
	for _, r := range adv.References {
		if !tips[r.Hash()] {
			tips[r.Hash()] = true
			roots = append(roots, r.Hash())
		}
	}
	// Only visible refs can establish reachability, never client haves.
	var pending map[plumbing.Hash]plumbing.ObjectType
	for _, h := range wants {
		if _, checked := pending[h]; checked || tips[h] {
			continue
		}
		if pending == nil {
			if !s.allowReachable {
				policy, err := loadFilterPolicy(st)
				if err != nil {
					return err
				}
				if !policy.allow {
					return refuseWant(w, h)
				}
			}
			pending = make(map[plumbing.Hash]plumbing.ObjectType)
		}
		typ, err := s.EncodedObjectType(h)
		if err != nil || !s.allowReachable && typ != plumbing.TreeObject && typ != plumbing.BlobObject {
			return refuseWant(w, h)
		}
		pending[h] = typ
	}
	if len(pending) == 0 {
		return nil
	}
	if err := revwalk.RemoveReachable(st, roots, pending); err != nil {
		return err
	}
	for h := range pending {
		return refuseWant(w, h)
	}
	return nil
}

func refuseWant(w io.Writer, h plumbing.Hash) error {
	err := fmt.Errorf("upload-pack: not our ref %s", h)
	if _, writeErr := pktline.Writef(w, "ERR %s\n", err); writeErr != nil {
		return writeErr
	}
	return err
}
