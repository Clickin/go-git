package diff

// Discard lines that cannot match before walking the edit graph. Keep the
// original indexes: change compaction still operates on the complete file.
func markMyers(a, b records) {
	start, n, m := 0, len(a.text), len(b.text)
	for start < n && start < m && a.text[start] == b.text[start] {
		start++
	}
	for start < n && start < m && a.text[n-1] == b.text[m-1] {
		n--
		m--
	}
	present := make(map[string]uint8)
	for _, s := range a.text {
		present[s] |= 1
	}
	for _, s := range b.text {
		present[s] |= 2
	}
	a, b = a.part(start, n), b.part(start, m)
	indexes := func(r records) []int {
		var keep []int
		for i, s := range r.text {
			if present[s] == 3 {
				keep = append(keep, i)
			} else {
				r.changed[i] = true
			}
		}
		return keep
	}
	x, y := indexes(a), indexes(b)
	size := len(x) + len(y) + 3
	search := myersSearch{a, b, make([]int, size), make([]int, size)}
	search.compare(x, y)
}

type myersSearch struct {
	a, b              records
	forward, backward []int
}

func (s myersSearch) compare(x, y []int) {
	for len(x) > 0 && len(y) > 0 && s.a.text[x[0]] == s.b.text[y[0]] {
		x, y = x[1:], y[1:]
	}
	for len(x) > 0 && len(y) > 0 && s.a.text[x[len(x)-1]] == s.b.text[y[len(y)-1]] {
		x, y = x[:len(x)-1], y[:len(y)-1]
	}
	if len(x) == 0 || len(y) == 0 {
		for _, i := range x {
			s.a.changed[i] = true
		}
		for _, j := range y {
			s.b.changed[j] = true
		}
		return
	}
	i, j := s.middle(x, y)
	s.compare(x[:i], y[:j])
	s.compare(x[i:], y[j:])
}

// Search from both ends in descending diagonal order. The first crossing
// chooses the same side of ambiguous matches as Git's linear-space Myers.
func (s myersSearch) middle(x, y []int) (int, int) {
	n, m := len(x), len(y)
	f, b := s.forward, s.backward
	zero := m + 1
	delta := n - m
	f[zero], b[zero+delta] = 0, n
	lo, hi, backLo, backHi := 0, 0, delta, delta
	for cost := 1; ; cost++ {
		if lo > -m {
			lo--
			f[zero+lo-1] = -1
		} else {
			lo++
		}
		if hi < n {
			hi++
			f[zero+hi+1] = -1
		} else {
			hi--
		}
		bestI, bestJ := 0, 0
		for d := hi; d >= lo; d -= 2 {
			k := zero + d
			i := max(f[k-1]+1, f[k+1])
			j := i - d
			for i < n && j < m && s.a.text[x[i]] == s.b.text[y[j]] {
				i++
				j++
			}
			f[k] = i
			if delta&1 != 0 && backLo <= d && d <= backHi && b[k] <= i {
				return i, j
			}
			if i <= n && j <= m && i+j > bestI+bestJ {
				bestI, bestJ = i, j
			}
		}
		if backLo > -m {
			backLo--
			b[zero+backLo-1] = n + 1
		} else {
			backLo++
		}
		if backHi < n {
			backHi++
			b[zero+backHi+1] = n + 1
		} else {
			backHi--
		}
		for d := backHi; d >= backLo; d -= 2 {
			k := zero + d
			i := min(b[k-1], b[k+1]-1)
			j := i - d
			for i > 0 && j > 0 && s.a.text[x[i-1]] == s.b.text[y[j-1]] {
				i--
				j--
			}
			b[k] = i
			if delta&1 == 0 && lo <= d && d <= hi && i <= f[k] {
				return i, j
			}
		}
		// Bound work in high-edit-distance regions rather than exploring the
		// entire quadratic graph. Git also uses a heuristic after 256 edits.
		if cost >= 256 && bestI+bestJ > 0 && bestI+bestJ < n+m {
			return bestI, bestJ
		}
	}
}
