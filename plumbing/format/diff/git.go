package diff

import (
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
)

// GitOptions selects Git-style metadata and hunk headers. Abbreviate may
// resolve collisions against the repository. Nil uses seven hex digits,
// the core.abbrev=auto minimum (no packed-object count estimate).
type GitOptions struct {
	QuotePath  bool
	Abbreviate func(plumbing.Hash) (string, error)
}

// NewGitEncoder creates a unified encoder for git diff output.
func NewGitEncoder(w io.Writer, contextLines int, opts GitOptions) *UnifiedEncoder {
	e := NewUnifiedEncoder(w, contextLines)
	e.git = &opts
	return e
}

func (o GitOptions) quote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 7 && c <= 13:
			b.WriteByte('\\')
			b.WriteByte("abtnvfr"[c-7])
		case c < 32 || c == 127 || o.QuotePath && c >= 128:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	if b.Len() == len(s) {
		return s
	}
	return `"` + b.String() + `"`
}

func (o GitOptions) id(f File) (string, error) {
	h := plumbing.ZeroHash
	if f != nil {
		h = f.Hash()
	}
	if o.Abbreviate != nil {
		return o.Abbreviate(h)
	}
	return h.String()[:7], nil
}

func (e *UnifiedEncoder) gitHeader(sb *strings.Builder, p FilePatch) error {
	a, b := p.Files()
	if a == nil && b == nil {
		return nil
	}
	left, right := a, b
	if left == nil {
		left = b
	}
	if right == nil {
		right = a
	}
	quote := e.git.quote
	src, dst := quote(e.srcPrefix+left.Path()), quote(e.dstPrefix+right.Path())
	fmt.Fprintf(sb, "diff --git %s %s\n", src, dst)
	switch {
	case a == nil:
		fmt.Fprintf(sb, "new file mode %o\n", b.Mode())
		src = "/dev/null"
	case b == nil:
		fmt.Fprintf(sb, "deleted file mode %o\n", a.Mode())
		dst = "/dev/null"
	case a.Mode() != b.Mode():
		fmt.Fprintf(sb, "old mode %o\nnew mode %o\n", a.Mode(), b.Mode())
	}
	if left.Path() != right.Path() {
		score := 100
		if s, ok := p.(interface{ Similarity() int }); ok && a.Hash() != b.Hash() {
			score = s.Similarity()
		}
		fmt.Fprintf(sb, "similarity index %d%%\nrename from %s\nrename to %s\n", score, quote(a.Path()), quote(b.Path()))
	}
	if a != nil && b != nil && a.Hash() == b.Hash() {
		return nil
	}
	old, err := e.git.id(a)
	if err != nil {
		return err
	}
	next, err := e.git.id(b)
	if err != nil {
		return err
	}
	fmt.Fprintf(sb, "index %s..%s", old, next)
	if a != nil && b != nil && a.Mode() == b.Mode() {
		fmt.Fprintf(sb, " %o", a.Mode())
	}
	sb.WriteByte('\n')
	if p.IsBinary() {
		fmt.Fprintf(sb, "Binary files %s and %s differ\n", src, dst)
	} else if len(p.Chunks()) > 0 {
		if strings.Contains(src, " ") {
			src += "\t"
		}
		if strings.Contains(dst, " ") {
			dst += "\t"
		}
		fmt.Fprintf(sb, "--- %s\n+++ %s\n", src, dst)
	}
	return nil
}

func gitHunks(sb *strings.Builder, g *hunksGenerator, color ColorConfig) {
	if len(g.chunks) == 0 || len(g.chunks) == 1 && g.chunks[0].Type() == Equal {
		return
	}
	var old []string
	for _, c := range g.chunks {
		if c.Type() != Add {
			old = append(old, splitLines(c.Content())...)
		}
	}
	pos := 0
	var name string
	for _, h := range g.Generate() {
		if h.fromCount == 0 {
			h.fromLine = max(0, h.fromLine-1)
		}
		if h.toCount == 0 {
			h.toLine = max(0, h.toLine-1)
		}
		before := h.fromLine - 1
		if h.fromCount == 0 {
			before++
		}
		for ; pos < before; pos++ {
			line := old[pos]
			c := line[0]
			if c == '_' || c == '$' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' {
				name = strings.TrimRight(line[:min(80, len(line))], " \t\r\n\v\f")
			}
		}
		h.ctxPrefix = name
		h.writeTo(sb, color)
	}
}
