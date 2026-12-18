package object

import (
	"fmt"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
)

func TestGitRenameLimit(t *testing.T) {
	// Exact pairs must survive even when the remaining matrix exceeds 1000².
	var changes Changes
	for i := range 1002 {
		a := ChangeEntry{Name: fmt.Sprintf("a/%d", i), TreeEntry: TreeEntry{Mode: filemode.Regular, Hash: plumbing.NewHash(fmt.Sprintf("%040x", i+1))}}
		b := a
		b.Name = fmt.Sprintf("b/%d", i)
		if i != 0 {
			b.TreeEntry.Hash = plumbing.NewHash(fmt.Sprintf("%040x", i+2000))
		}
		changes = append(changes, &Change{From: a}, &Change{To: b})
	}
	got, err := DetectGitRenames(t.Context(), changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(changes)-1 || got[1001].From.Name != "a/0" || got[1001].To.Name != "b/0" || got[1001].Similarity != 100 {
		t.Fatal("expected only the exact match")
	}
}
