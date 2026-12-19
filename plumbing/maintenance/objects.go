package maintenance

import (
	"bytes"
	"errors"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v6/internal/fsck"
	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

var errFormat = errors.New("invalid object format")

// Keep only the graph, never commit messages, tree paths or blob contents.
type graph struct {
	objects  map[plumbing.Hash]*node
	check    bool
	strict   bool
	pending  []plumbing.Hash
	metadata map[metadata]bool
	warn     func(plumbing.Hash, string)
}
type node struct {
	children                  []*node
	kind, want                plumbing.ObjectType
	live, recent, kept, loose bool
}

func (g *graph) get(id plumbing.Hash) *node {
	n := g.objects[id]
	if n == nil {
		n = &node{}
		g.objects[id] = n
	}
	return n
}
func (g *graph) link(n *node, id plumbing.Hash, t plumbing.ObjectType) error {
	child := g.get(id)
	if child.want != 0 && child.want != t {
		return errFormat
	}
	child.want = t
	if g.pending != nil {
		if child.kind == 0 {
			g.pending = append(g.pending, id)
		}
	} else {
		n.children = append(n.children, child)
	}
	return nil
}
func (g *graph) add(id plumbing.Hash, kind plumbing.ObjectType, data []byte) error {
	n := g.get(id)
	if n.kind != 0 {
		return nil
	}
	n.kind = kind
	switch kind {
	case plumbing.BlobObject:
		return nil
	case plumbing.TreeObject:
		return g.tree(id, n, data)
	case plumbing.CommitObject, plumbing.TagObject:
		return g.headers(id, n, data)
	}
	return errFormat
}

type metadata struct {
	id      plumbing.Hash
	modules bool
}

func (g *graph) checkMetadata(st storer.EncodedObjectStorer) error {
	for item := range g.metadata {
		if err := fsck.Metadata(st, item.id, item.modules, g.strict); err != nil {
			return err
		}
	}
	return nil
}

func (g *graph) headers(id plumbing.Hash, n *node, data []byte) error {
	headers, _, separated := bytes.Cut(data, []byte("\n\n"))
	if g.check && !separated && !bytes.HasSuffix(data, []byte("\n")) {
		return errFormat
	}
	if bytes.IndexByte(headers, 0) >= 0 {
		return errFormat
	}
	rest := string(headers)
	take := func(key string) (string, bool) {
		if !strings.HasPrefix(rest, key) {
			return "", false
		}
		var val string
		val, rest, _ = strings.Cut(rest[len(key):], "\n")
		return val, true
	}
	oid := func(key string) (plumbing.Hash, bool) {
		s, _ := take(key)
		h, ok := plumbing.FromHex(s)
		return h, ok && h.Size() == id.Size()
	}
	if n.kind == plumbing.TagObject {
		h, ok := oid("object ")
		typ, _ := take("type ")
		t, err := plumbing.ParseObjectType(typ)
		tagName, tag := take("tag ")
		if !ok || err != nil || !tag {
			return errFormat
		}
		v, has := take("tagger ")
		if g.strict && (!has || plumbing.ValidateTagName(tagName) != nil) {
			return errFormat
		}
		if has && g.check && !fsck.ValidSignature(v, "") {
			return errFormat
		}
		return g.link(n, h, t)
	}
	tree, ok := oid("tree ")
	if !ok || g.link(n, tree, plumbing.TreeObject) != nil {
		return errFormat
	}
	for strings.HasPrefix(rest, "parent ") {
		p, ok := oid("parent ")
		if !ok || g.link(n, p, plumbing.CommitObject) != nil {
			return errFormat
		}
	}
	if g.check {
		for _, k := range []string{"author ", "committer "} {
			v, ok := take(k)
			if !ok || !fsck.ValidSignature(v, "") {
				return errFormat
			}
		}
	}
	return nil
}

// Git orders a directory as if its name ended with '/'. A file and a
// directory with the same name need not be adjacent in that order.
func (g *graph) tree(id plumbing.Hash, n *node, data []byte) error {
	var previous string
	files := make(map[string]bool)
	for len(data) > 0 {
		mode, tail, ok := bytes.Cut(data, []byte(" "))
		name, tail, terminated := bytes.Cut(tail, []byte{0})
		if !ok || !terminated || len(name) == 0 || len(tail) < id.Size() {
			return errFormat
		}
		m, err := strconv.ParseUint(string(mode), 8, 32)
		if err != nil {
			return errFormat
		}
		h, _ := plumbing.FromBytes(tail[:id.Size()])
		data = tail[id.Size():]
		dir := m&0170000 == 0040000
		if g.check {
			key := string(name)
			if dir {
				if files[key] {
					return errFormat
				}
				key += "/"
			} else {
				files[key] = true
			}
			if previous >= key {
				return errFormat
			}
			previous = key
			if g.warn != nil || g.strict {
				var warning string
				switch {
				case mode[0] == '0':
					warning = "zeroPaddedFilemode"
				case m != 0100644 && m != 0100755 && (m != 0100664 || g.strict) && m != 0040000 && m != 0120000 && m != 0160000:
					warning = "badFilemode"
				case pathutil.IsHFSDotGit(string(name)) || pathutil.IsNTFSDotGit(string(name)):
					warning = "hasDotgit"
				case string(name) == ".":
					warning = "hasDot"
				case string(name) == "..":
					warning = "hasDotdot"
				case bytes.IndexByte(name, '/') >= 0:
					warning = "fullPathname"
				case h.IsZero():
					warning = "nullSha1"
				}
				if warning != "" {
					if g.strict {
						return errFormat
					}
					g.warn(id, warning)
				}
			}
			modules := pathutil.IsHFSDotGitmodules(string(name)) || pathutil.IsNTFSDotGitmodules(string(name))
			attrs := pathutil.IsHFSDotGitattributes(string(name)) || pathutil.IsNTFSDotGitattributes(string(name))
			if m == 0120000 && (modules || g.strict && (attrs || pathutil.IsHFSDotGitignore(string(name)) || pathutil.IsNTFSDotGitignore(string(name)))) {
				return errFormat
			}
			if modules || attrs && m != 0120000 {
				if g.metadata == nil {
					g.metadata = make(map[metadata]bool)
				}
				g.metadata[metadata{h, modules}] = true
			}
		}
		if m&0170000 == 0160000 {
			continue
		}
		t := plumbing.BlobObject
		if dir {
			t = plumbing.TreeObject
		}
		if err = g.link(n, h, t); err != nil {
			return err
		}
	}
	return nil
}
