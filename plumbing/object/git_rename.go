package object

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
)

// DetectGitRenames applies Git's default -M policy to a (possibly path-limited)
// tree diff. Match exact objects first, then score regular files by copied
// bytes. No copies, directory inference or special basename pre-pass.
func DetectGitRenames(ctx context.Context, changes Changes) (Changes, error) {
	return detectGitRenames(ctx, changes, false)
}

func detectGitRenames(ctx context.Context, changes Changes, merge bool) (Changes, error) {
	var src, dst []ChangeEntry
	var out Changes
	exact := map[plumbing.Hash][]int{}
	for _, c := range changes {
		switch {
		case c.From == empty:
			dst = append(dst, c.To)
		case c.To == empty:
			h := c.From.TreeEntry.Hash
			exact[h] = append(exact[h], len(src))
			src = append(src, c.From)
		default:
			out = append(out, c)
		}
	}
	pair := func(i, j, score int) {
		out = append(out, &Change{From: src[i], To: dst[j], Similarity: score})
		src[i], dst[j] = empty, empty
	}
	matched := map[plumbing.Hash]bool{}
	for j, d := range dst {
		if merge && (matched[d.TreeEntry.Hash] || len(exact[d.TreeEntry.Hash]) > 1) {
			return nil, errAmbiguousRename
		}
		best := -1
		for _, i := range exact[d.TreeEntry.Hash] {
			if src[i] == empty || src[i].TreeEntry.Mode&0170000 != d.TreeEntry.Mode&0170000 {
				continue
			}
			if best < 0 {
				best = i
			}
			if path.Base(src[i].Name) == path.Base(d.Name) {
				best = i
				break
			}
		}
		if best >= 0 {
			if merge {
				matched[d.TreeEntry.Hash] = true
			}
			pair(best, j, 100)
		}
	}
	used := func(e ChangeEntry) bool { return e == empty }
	src = slices.DeleteFunc(src, used)
	dst = slices.DeleteFunc(dst, used)
	limit := 1000
	if merge {
		limit = 7000
		if len(dst) > 0 && len(src) > limit*limit/len(dst) {
			return nil, errRenameLimit
		}
	}
	if len(src) > 0 && len(dst) > 0 && len(src) <= limit*limit/len(dst) {
		candidates, err := gitCandidates(ctx, src, dst)
		if err != nil {
			return nil, err
		}
		for _, p := range candidates {
			if merge && (src[p.deleted] == empty || dst[p.added] == empty) {
				return nil, errAmbiguousRename
			}
			if src[p.deleted] != empty && dst[p.added] != empty {
				pair(p.deleted, p.added, p.score/600)
			}
		}
	}
	for _, e := range src {
		if e != empty {
			out = append(out, &Change{From: e})
		}
	}
	for _, e := range dst {
		if e != empty {
			out = append(out, &Change{To: e})
		}
	}
	name := func(c *Change) string {
		if c.To != empty {
			return c.To.Name
		}
		return c.From.Name
	}
	slices.SortFunc(out, func(a, b *Change) int { return strings.Compare(name(a), name(b)) })
	return out, nil
}

func gitCandidates(ctx context.Context, src, dst []ChangeEntry) (similarityMatrix, error) {
	cache := map[plumbing.Hash]*spans{}
	var pairs similarityMatrix
	for j, d := range dst {
		if d.TreeEntry.Mode&0170000 != filemode.Regular&0170000 {
			continue
		}
		var candidates similarityMatrix
		for i, s := range src {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if s.TreeEntry.Mode&0170000 != filemode.Regular&0170000 {
				continue
			}
			a, err := fileSpans(s, cache)
			if err != nil {
				return nil, err
			}
			b, err := fileSpans(d, cache)
			if err != nil {
				return nil, err
			}
			if score := a.score(b); score >= 30000 {
				candidates = append(candidates, similarityPair{deleted: i, added: j, score: score})
			}
		}
		slices.SortStableFunc(candidates, func(a, b similarityPair) int { return cmp.Compare(b.score, a.score) })
		pairs = append(pairs, candidates[:min(4, len(candidates))]...)
	}
	sameName := func(p similarityPair) bool { return path.Base(src[p.deleted].Name) == path.Base(dst[p.added].Name) }
	slices.SortStableFunc(pairs, func(a, b similarityPair) int {
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		if sameName(a) == sameName(b) {
			return 0
		}
		if sameName(a) {
			return -1
		}
		return 1
	})
	return pairs, nil
}

type spans struct {
	size   int64
	counts map[uint32]int64
}

// Git diffcore counts bytes in newline- or 64-byte-delimited spans, skipping
// CR before LF in text but using the original file size as denominator.
func fileSpans(e ChangeEntry, cache map[plumbing.Hash]*spans) (*spans, error) {
	if s := cache[e.TreeEntry.Hash]; s != nil {
		return s, nil
	}
	f, err := patchFile(e)
	if err != nil {
		return nil, err
	}
	data, err := f.Contents()
	if err != nil {
		return nil, err
	}
	text := !strings.Contains(data[:min(8000, len(data))], "\x00")
	s := &spans{f.Size, map[uint32]int64{}}
	var a, b uint32
	var n int64
	for i := 0; i < len(data); i++ {
		c := data[i]
		if text && c == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			continue
		}
		a, b = (a<<7^b>>25)+uint32(c), b<<7^a>>25
		n++
		if n == 64 || c == '\n' || i+1 == len(data) {
			s.counts[(a+b*97)%107927] += n
			a, b, n = 0, 0, 0
		}
	}
	cache[e.TreeEntry.Hash] = s
	return s, nil
}

func (s *spans) score(d *spans) int {
	size := max(s.size, d.size)
	if size == 0 || min(s.size, d.size)*2 < size {
		return 0
	}
	if len(s.counts) > len(d.counts) {
		s, d = d, s
	}
	var copied int64
	for k, v := range s.counts {
		copied += min(v, d.counts[k])
	}
	return int(copied * 60000 / size)
}
