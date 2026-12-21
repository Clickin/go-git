package maintenance

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRepackOracle(t *testing.T) {
	if dir := os.Getenv("GO_GIT_TEST_REPACK_CHILD"); dir != "" {
		inv, err := open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = inv.repack(t.Context(), time.Now().Add(-14*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		// Stop after publication but before the first old file is retired.
		p, err := os.FindProcess(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Kill(); err != nil {
			t.Fatal(err)
		}
		// On macOS Kill can return before the signal terminates this process.
		time.Sleep(time.Second)
		t.Fatal("child survived Kill")
	}
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.org", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.org")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--bare", "--template=", "-b", "main")
	git("", "config", "pack.writeReverseIndex", "true")
	tree := git("", "mktree")
	commit := func(msg string) string { return git(msg, "commit-tree", tree) }
	main := commit("main")
	git("", "update-ref", "refs/heads/main", main)
	git("", "repack", "-ad")
	packs := func() []string {
		files, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	kept := packs()[0]
	info, err := os.Stat(kept)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(strings.TrimSuffix(kept, ".pack")+".keep", nil, 0600); err != nil {
		t.Fatal(err)
	}
	git("", "update-ref", "refs/yona/keep/test", commit("hidden"))
	git("", "repack", "-ad")
	if len(packs()) != 2 {
		t.Fatal(packs())
	}
	for _, pack := range packs() {
		if pack == kept {
			continue
		}
		files, err := filepath.Glob(strings.TrimSuffix(pack, ".pack") + ".*")
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if err = os.Rename(file, filepath.Join(filepath.Dir(file), "renamed"+filepath.Ext(file))); err != nil {
				t.Fatal(err)
			}
		}
	}
	oldRev := filepath.Join(dir, "objects", "pack", "renamed.rev")
	if _, err := os.Stat(oldRev); err != nil {
		t.Fatal(err)
	}
	git("", "update-ref", "--no-deref", "HEAD", commit("detached"))
	logTip := commit("reflog")
	git("", "update-ref", "--create-reflog", "refs/heads/log", logTip)
	git("", "update-ref", "refs/heads/log", main)
	young := git("young", "hash-object", "-w", "--stdin")
	old := git("old", "hash-object", "-w", "--stdin")
	age := time.Now().Add(-15 * 24 * time.Hour)
	loose := func(id string) string { return filepath.Join(dir, "objects", id[:2], id[2:]) }
	for _, id := range []string{old, logTip} {
		if err = os.Chtimes(loose(id), age, age); err != nil {
			t.Fatal(err)
		}
	}
	reachable := func() []string {
		ids := strings.Fields(git("", "rev-list", "--objects", "--no-object-names", "--all", "--reflog"))
		slices.Sort(ids)
		return ids
	}
	before := reachable()
	cli := t.TempDir()
	if err = os.CopyFS(cli, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	git("", "-C", cli, "-c", "gc.pruneExpire=2.weeks.ago", "-c", "gc.autoDetach=false", "gc")
	oracle := strings.Fields(git("", "-C", cli, "rev-list", "--objects", "--no-object-names", "--all", "--reflog"))
	slices.Sort(oracle)
	if !slices.Equal(before, oracle) {
		t.Fatal("unexpected oracle reachability change")
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRepackOracle$")
	child.Env = append(os.Environ(), "GO_GIT_TEST_REPACK_CHILD="+dir)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != -1 || len(packs()) != 3 {
		t.Fatalf("interruption: %s %v %v", out, err, packs())
	}
	verify := func() {
		for _, pack := range packs() {
			base := strings.TrimSuffix(pack, ".pack")
			if _, err := os.Stat(base + ".rev"); err != nil {
				t.Fatal(err)
			}
			git("", "verify-pack", base+".idx")
			git("", "index-pack", "--verify", "--rev-index", pack)
		}
		git("", "fsck", "--strict", "--no-dangling")
		if !slices.Equal(before, reachable()) {
			t.Fatal("reachable set changed")
		}
		if err := Check(t.Context(), dir, nil); err != nil {
			t.Fatal(err)
		}
	}
	verify()
	if err = Repack(t.Context(), dir, time.Now().Add(-14*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	verify()
	if len(packs()) != 2 {
		t.Fatal(packs())
	}
	if _, err := os.Stat(oldRev); !os.IsNotExist(err) {
		t.Fatalf("obsolete reverse index: %v", err)
	}
	after, err := os.Stat(kept)
	if err != nil || !os.SameFile(info, after) {
		t.Fatal("changed kept pack")
	}
	if _, err = os.Stat(loose(young)); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(loose(old)); !os.IsNotExist(err) {
		t.Fatal("old unreachable object retained")
	}
	if _, err = os.Stat(filepath.Join(dir, "refs", "yona", "keep", "test")); !os.IsNotExist(err) {
		t.Fatal("loose ref not packed")
	}
}
