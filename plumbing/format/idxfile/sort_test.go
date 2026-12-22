package idxfile

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSortByOffset(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2))
	for _, limit := range []uint64{1 << 15, 1 << 31, 1 << 40, 1 << 63} {
		for _, n := range []int{0, 1, 100, 1<<12 - 1, 1 << 12, 100_000} {
			rows := make([]PackPosition, n)
			for i := range rows {
				rows[i] = PackPosition{rng.Uint64N(limit), uint32(i), uint32(i)}
			}
			want := slices.Clone(rows)
			slices.SortStableFunc(want, func(a, b PackPosition) int { return cmp.Compare(a.Offset, b.Offset) })
			got := sortByOffset(rows)
			if n < 1<<12 { // the small path is not stable for equal offsets
				require.True(t, slices.IsSortedFunc(got, func(a, b PackPosition) int { return cmp.Compare(a.Offset, b.Offset) }))
				continue
			}
			require.Equal(t, want, got)
		}
	}
}
