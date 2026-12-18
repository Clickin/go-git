package diff

import (
	"slices"
	"strings"
	"testing"

	dmp "github.com/sergi/go-diff/diffmatchpatch"
)

func TestHistogram(t *testing.T) {
	repeated := strings.Repeat("x\n", 70)
	want := []dmp.Diff{{Type: dmp.DiffInsert, Text: repeated}, {Type: dmp.DiffEqual, Text: "unique\n"}, {Type: dmp.DiffDelete, Text: repeated}}
	if got := Histogram("unique\n"+repeated, repeated+"unique\n"); !slices.Equal(got, want) {
		t.Fatalf("low frequency anchor: %v", got)
	}
	a, b := repeated+"end", "start\n"+repeated
	if got := Histogram(a, b); !slices.Equal(got, Myers(a, b)) || Src(got) != a || Dst(got) != b {
		t.Fatalf("fallback: %v", got)
	}
}

func FuzzHistogram(f *testing.F) {
	f.Add("one\ntwo\nthree\n", "two\none\n")
	f.Add("x\nx\ny\nx\n", "y\nx\nx\n")
	f.Fuzz(func(t *testing.T, a, b string) {
		for _, got := range [][]dmp.Diff{Histogram(a, b), Myers(a, b)} {
			if Src(got) != a || Dst(got) != b {
				t.Fatal("edits do not reconstruct input")
			}
		}
	})
}
