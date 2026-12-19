package transport

import (
	"bufio"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage"
)

func (q *ReceiveQuarantine) policy(st storage.Storer, c *packp.Command) error {
	ref, err := st.Reference(c.Name)
	if err == nil && (ref.Type() != plumbing.HashReference || ref.Hash() != c.Old) || err != nil && (!errors.Is(err, plumbing.ErrReferenceNotFound) || !c.Old.IsZero()) {
		return storage.ErrReferenceHasChanged
	}
	if c.Action() == packp.Delete {
		if q.DenyDeletes {
			return errors.New("deletion prohibited")
		}
		if q.DenyDeleteCurrent {
			head, err := st.Reference(plumbing.HEAD)
			if err != nil || head.Target() == c.Name {
				return errors.New("deletion of the current branch prohibited")
			}
		}
	}
	if q.DenyNonFastForwards && c.Name.IsBranch() && c.Action() == packp.Update {
		old, err := object.GetCommit(st, c.Old)
		if err != nil {
			return ErrMissingObject
		}
		next, err := object.GetCommit(st, c.New)
		if err != nil {
			return ErrMissingObject
		}
		if ok, err := old.IsAncestor(next); err != nil || !ok {
			return errors.New("non-fast-forward")
		}
	}
	return nil
}

type objectLink struct {
	id   plumbing.Hash
	kind plumbing.ObjectType
}

func (q *ReceiveQuarantine) check(st *incomingStorage, idx *idxfile.MemoryIndex, commands []*packp.Command) error {
	var todo []objectLink
	if q.Fsck && idx != nil {
		it, err := idx.Entries()
		if err != nil {
			return err
		}
		defer it.Close()
		for {
			entry, err := it.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			todo = append(todo, objectLink{entry.Hash, plumbing.AnyObject})
		}
	}
	for _, cmd := range commands {
		if cmd.New.IsZero() {
			continue
		}
		kind := plumbing.AnyObject
		if cmd.Name.IsBranch() {
			kind = plumbing.CommitObject
		}
		todo = append(todo, objectLink{cmd.New, kind})
	}
	// As with rev-list --not --all, an existing tip is a connectivity
	// boundary, not a reason to re-read the entire history on every push.
	published := make(map[plumbing.Hash]bool)
	if len(todo) > 0 {
		refs, err := st.IterReferences()
		if err != nil {
			return err
		}
		if err = refs.ForEach(func(ref *plumbing.Reference) error {
			if ref.Type() == plumbing.HashReference {
				published[ref.Hash()] = true
			}
			return st.ctx.Err()
		}); err != nil {
			return err
		}
	}
	seen := make(map[plumbing.Hash]plumbing.ObjectType)
	for len(todo) > 0 {
		if err := st.ctx.Err(); err != nil {
			return err
		}
		link := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		kind, ok := seen[link.id]
		if !ok {
			var err error
			kind, err = st.EncodedObjectType(link.id)
			if err != nil {
				return ErrMissingObject
			}
			seen[link.id] = kind
		}
		if link.kind != plumbing.AnyObject && kind != link.kind {
			return ErrMissingObject
		}
		if ok || kind == plumbing.BlobObject {
			continue
		}
		var err error
		strict := false
		if q.Fsck && idx != nil {
			strict, err = idx.Contains(link.id)
			if err != nil {
				return err
			}
		}
		if published[link.id] && !strict {
			continue
		}
		todo, err = followLinks(st, link.id, kind, todo, strict)
		if err != nil {
			return errors.New("invalid object or missing necessary objects")
		}
	}
	return nil
}

func followLinks(st *incomingStorage, id plumbing.Hash, kind plumbing.ObjectType, todo []objectLink, strict bool) ([]objectLink, error) {
	if strict && (kind == plumbing.CommitObject || kind == plumbing.TagObject) {
		if err := checkHeaders(st, id, kind); err != nil {
			return nil, err
		}
	}
	o, err := object.GetObject(st, id)
	if err != nil {
		return nil, err
	}
	switch v := o.(type) {
	case *object.Commit:
		todo = append(todo, objectLink{v.TreeHash, plumbing.TreeObject})
		for _, p := range v.ParentHashes {
			todo = append(todo, objectLink{p, plumbing.CommitObject})
		}
	case *object.Tag:
		todo = append(todo, objectLink{v.Target, v.TargetType})
	case *object.Tree:
		if strict {
			if err := v.Validate(); err != nil {
				return nil, err
			}
		}
		for _, e := range v.Entries {
			if strict {
				modules := pathutil.IsHFSDotGitmodules(e.Name) || pathutil.IsNTFSDotGitmodules(e.Name)
				attrs := pathutil.IsHFSDotGitattributes(e.Name) || pathutil.IsNTFSDotGitattributes(e.Name)
				if e.Mode == filemode.Symlink && (modules || attrs || pathutil.IsHFSDotGitignore(e.Name) || pathutil.IsNTFSDotGitignore(e.Name)) {
					return nil, ErrMissingObject
				}
				if modules || attrs {
					if err := checkMetadata(st, e.Hash, modules); err != nil {
						return nil, err
					}
				}
			}
			if e.Mode == filemode.Submodule {
				continue
			}
			t := plumbing.BlobObject
			if e.Mode == filemode.Dir {
				t = plumbing.TreeObject
			}
			todo = append(todo, objectLink{e.Hash, t})
		}
	default:
		return nil, ErrMissingObject
	}
	return todo, nil
}

func checkMetadata(st *incomingStorage, id plumbing.Hash, modules bool) error {
	o, err := st.EncodedObject(plumbing.BlobObject, id)
	if err != nil {
		return err
	}
	if !modules && o.Size() >= 100<<20 {
		return ErrMissingObject
	}
	r, err := o.Reader()
	if err != nil {
		return err
	}
	defer r.Close()
	if !modules {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 2048), 2048)
		for scanner.Scan() {
		}
		return scanner.Err()
	}
	var cfg config.Config
	if err = config.NewDecoder(r).Decode(&cfg); err != nil {
		return err
	}
	for _, sub := range cfg.Section("submodule").Subsections {
		if !pathutil.ValidStorageName(sub.Name) {
			return ErrMissingObject
		}
		for _, option := range sub.Options {
			v := option.Value
			switch strings.ToLower(option.Key) {
			case "path", "url":
				if strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\r\n") {
					return ErrMissingObject
				}
			case "update":
				if strings.HasPrefix(v, "!") {
					return ErrMissingObject
				}
			}
		}
	}
	return nil
}

var validIdent = regexp.MustCompile(`^[^<>]* <[^<>]*> (0|[1-9][0-9]*) [+-][0-9]{4}$`)

func validSignature(line, key string) bool {
	value, ok := strings.CutPrefix(line, key)
	if !ok {
		return false
	}
	m := validIdent.FindStringSubmatch(value)
	if m == nil {
		return false
	}
	_, err := strconv.ParseInt(m[1], 10, 64)
	return err == nil
}

func checkHeaders(st *incomingStorage, id plumbing.Hash, kind plumbing.ObjectType) error {
	o, err := st.EncodedObject(kind, id)
	if err != nil {
		return err
	}
	r, err := o.Reader()
	if err != nil {
		return err
	}
	defer r.Close()
	b := bufio.NewReader(r)
	var fields []string
	for {
		line, err := b.ReadString('\n')
		if err != nil || strings.ContainsRune(line, 0) {
			return ErrMissingObject
		}
		if line == "\n" {
			break
		}
		fields = append(fields, strings.TrimSuffix(line, "\n"))
	}
	if len(fields) < 3 {
		return ErrMissingObject
	}
	validID := func(line, key string) bool {
		v, ok := strings.CutPrefix(line, key)
		return ok && len(v) == 2*id.Size() && plumbing.IsHash(v)
	}
	if kind == plumbing.TagObject {
		if len(fields) > 3 && strings.HasPrefix(fields[3], "tagger ") && !validSignature(fields[3], "tagger ") {
			return ErrMissingObject
		}
		if !validID(fields[0], "object ") || !strings.HasPrefix(fields[1], "type ") || !strings.HasPrefix(fields[2], "tag ") {
			return ErrMissingObject
		}
		return nil
	}
	if !validID(fields[0], "tree ") {
		return ErrMissingObject
	}
	fields = fields[1:]
	for len(fields) > 0 && strings.HasPrefix(fields[0], "parent ") {
		if !validID(fields[0], "parent ") {
			return ErrMissingObject
		}
		fields = fields[1:]
	}
	for _, key := range []string{"author ", "committer "} {
		if len(fields) == 0 || !validSignature(fields[0], key) {
			return ErrMissingObject
		}
		fields = fields[1:]
	}
	return nil
}
