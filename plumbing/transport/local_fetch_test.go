package transport

import (
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

func TestFetchLocalFsckOracle(t *testing.T) {
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	git := func(dir, body string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"-C", dir}, args...)...)
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(args, err)
		}
		return strings.TrimSpace(string(out))
	}
	source := t.TempDir()
	git(source, "", "init", "--bare", "--template=", "-b", "main")
	blob, err := hex.DecodeString(git(source, "data", "hash-object", "-w", "--stdin"))
	if err != nil {
		t.Fatal(err)
	}
	tree := git(source, "100644 .git\x00"+string(blob), "hash-object", "-w", "--literally", "-t", "tree", "--stdin")
	sig := "Test <test@example.org> 1234567890 +0000\n"
	id := git(source, "tree "+tree+"\nauthor "+sig+"committer "+sig+"\nmessage\n", "hash-object", "-w", "-t", "commit", "--stdin")
	git(source, "", "update-ref", "refs/heads/main", id)
	src := filesystem.NewStorage(osfs.New(source), nil)
	defer src.Close()
	const heads = "+refs/heads/*:refs/heads/*"
	for _, settings := range [][]string{{"receive", "true"}, {"transfer", "true"}, {"fetch", "true"}, {"transfer", "true", "fetch", "false"}} {
		t.Run(strings.Join(settings, "-"), func(t *testing.T) {
			dir, cli := t.TempDir(), t.TempDir()
			for _, d := range []string{dir, cli} {
				git(d, "", "init", "--bare", "--template=", "-b", "main")
				for i := 0; i < len(settings); i += 2 {
					git(d, "", "config", settings[i]+".fsckObjects", settings[i+1])
				}
			}
			want := exec.CommandContext(t.Context(), exe, "-C", cli, "fetch", "--no-tags", source, heads).Run()
			dst := filesystem.NewStorage(osfs.New(dir), nil)
			defer dst.Close()
			got := FetchLocal(t.Context(), src, dst, nil, heads)
			if (got == nil) != (want == nil) {
				t.Fatalf("local %v vs Git %v", got, want)
			}
			if got != nil {
				files, err := os.ReadDir(filepath.Join(dir, "objects", "pack"))
				if err != nil || len(files) != 0 || git(dir, "", "for-each-ref") != "" {
					t.Fatal("published failed fetch")
				}
			}
		})
	}
}
