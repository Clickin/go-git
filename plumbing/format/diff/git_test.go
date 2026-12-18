package diff

import (
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing/filemode"
)

func TestGitEncoder(t *testing.T) {
	var out strings.Builder
	p := testPatch{filePatches: []testFilePatch{{
		from: &testFile{mode: filemode.Regular, path: "한\told", seed: "something"},
		to:   &testFile{mode: filemode.Executable, path: "한 new", seed: "something"},
	}, {
		from:   &testFile{mode: filemode.Regular, path: "a b", seed: "something"},
		to:     &testFile{mode: filemode.Regular, path: "a b", seed: "otherthing"},
		chunks: []testChunk{{"func f() {\r\n  a\n", Equal}, {"old\n", Delete}, {"new", Add}},
	}}}
	if err := NewGitEncoder(&out, 0, GitOptions{}).Encode(p); err != nil {
		t.Fatal(err)
	}
	want := "diff --git \"a/한\\told\" b/한 new\nold mode 100644\nnew mode 100755\nsimilarity index 100%\nrename from \"한\\told\"\nrename to 한 new\n" +
		"diff --git a/a b b/a b\nindex a459bc2..6879395 100644\n--- a/a b\t\n+++ b/a b\t\n@@ -3 +3 @@ func f() {\n-old\n+new\n\\ No newline at end of file\n"
	if got := out.String(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
