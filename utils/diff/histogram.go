package diff

import (
	"strings"

	dmp "github.com/sergi/go-diff/diffmatchpatch"
)

// Histogram uses low-frequency matching runs as anchors, as in Git's
// xhistogram. Regions with only high-frequency matches fall back to Myers.
func Histogram(src, dst string) []dmp.Diff {
	a, b := lines(src), lines(dst)
	markHistogram(a, b)
	return edits(a, b)
}

// Myers applies the same change-group compaction as Histogram, without
// Git's optional indentation heuristic.
func Myers(src, dst string) []dmp.Diff {
	a, b := lines(src), lines(dst)
	markMyers(a, b)
	return edits(a, b)
}

type records struct {
	text    []string
	changed []bool
}

func lines(s string) records {
	l := strings.SplitAfter(s, "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return records{l, make([]bool, len(l))}
}

func (r records) part(i, j int) records { return records{r.text[i:j], r.changed[i:j]} }

func markHistogram(a, b records) {
	for len(a.text) > 0 && len(b.text) > 0 {
		i, j, n, fallback := anchor(a.text, b.text)
		if fallback {
			markMyers(a, b)
			return
		}
		if n == 0 {
			break
		}
		markHistogram(a.part(0, i), b.part(0, j))
		a, b = a.part(i+n, len(a.text)), b.part(j+n, len(b.text))
	}
	for i := range a.changed {
		a.changed[i] = true
	}
	for j := range b.changed {
		b.changed[j] = true
	}
}

func anchor(a, b []string) (x, y, size int, fallback bool) {
	const chainLimit = 64
	positions := make(map[string][]int)
	for i, line := range a {
		positions[line] = append(positions[line], i)
	}
	best := chainLimit + 1
	for j := 0; j < len(b); {
		next, skip := j+1, 0
		matches := positions[b[j]]
		if len(matches) > 0 {
			fallback = true
		}
		if len(matches) <= best {
			for _, i := range matches {
				if i < skip {
					continue
				}
				left, right, rarity := 0, 1, len(matches)
				for i > left && j > left && a[i-left-1] == b[j-left-1] {
					left++
					rarity = min(rarity, len(positions[a[i-left]]))
				}
				for i+right < len(a) && j+right < len(b) && a[i+right] == b[j+right] {
					rarity = min(rarity, len(positions[a[i+right]]))
					right++
				}
				next, skip = max(next, j+right), i+right
				if left+right > size || rarity < best {
					x, y, size, best = i-left, j-left, left+right, rarity
				}
			}
		}
		j = next
	}
	return x, y, size, fallback && best > chainLimit
}

// A change group is the (possibly empty) gap between two matched lines.
// Slide equivalent boundaries together, preferring replacements over two
// separate edits and otherwise the last possible position.
func compact(a, b records) {
	other := []bool{false}
	for _, changed := range b.changed {
		if changed {
			other[len(other)-1] = true
		} else {
			other = append(other, false)
		}
	}
	for i, g := 0, 0; i < len(a.text); i, g = i+1, g+1 {
		if !a.changed[i] {
			continue
		}
		end := i
		for end < len(a.text) && a.changed[end] {
			end++
		}
		for {
			count := end - i
			for i > 0 && a.text[i-1] == a.text[end-1] {
				i--
				end--
				g--
				a.changed[i], a.changed[end] = true, false
				for i > 0 && a.changed[i-1] {
					i--
				}
			}
			match := -1
			for {
				if other[g] {
					match = g
				}
				if end == len(a.text) || a.text[i] != a.text[end] {
					break
				}
				a.changed[i], a.changed[end] = false, true
				i++
				end++
				g++
				for end < len(a.text) && a.changed[end] {
					end++
				}
			}
			if count != end-i {
				continue
			}
			for match >= 0 && g > match {
				i--
				end--
				g--
				a.changed[i], a.changed[end] = true, false
			}
			break
		}
		i = end
	}
}

func edits(a, b records) []dmp.Diff {
	compact(a, b)
	compact(b, a)
	var out []dmp.Diff
	emit := func(op dmp.Operation, lines []string) {
		if len(lines) > 0 {
			out = append(out, dmp.Diff{Type: op, Text: strings.Join(lines, "")})
		}
	}
	for i, j := 0, 0; i < len(a.text) || j < len(b.text); {
		start := i
		for i < len(a.text) && a.changed[i] {
			i++
		}
		emit(dmp.DiffDelete, a.text[start:i])
		start = j
		for j < len(b.text) && b.changed[j] {
			j++
		}
		emit(dmp.DiffInsert, b.text[start:j])
		start = i
		for i < len(a.text) && j < len(b.text) && !a.changed[i] && !b.changed[j] {
			i++
			j++
		}
		emit(dmp.DiffEqual, a.text[start:i])
	}
	return out
}
