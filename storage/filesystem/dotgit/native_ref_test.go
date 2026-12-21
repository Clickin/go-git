package dotgit

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"
)

func TestNativeReferenceCAS(t *testing.T) {
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	dir := t.TempDir()
	command := func(input string, args ...string) *exec.Cmd {
		c := exec.CommandContext(t.Context(), exe, args...)
		c.Dir = dir
		c.Env = []string{"HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		c.Stdin = strings.NewReader(input)
		return c
	}
	run := func(input string, args ...string) string {
		t.Helper()
		b, err := command(input, args...).Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(b))
	}
	run("", "init", "--bare", "--template=")
	d := New(osfs.New(dir))
	const name = "refs/tags/topic"
	ref := func(data string) *plumbing.Reference {
		return plumbing.NewReferenceFromStrings(name, run(data, "hash-object", "-w", "--stdin"))
	}
	old, next, other := ref("old"), ref("next"), ref("other")
	absent := plumbing.NewHashReference(name, plumbing.ZeroHash)
	require.NoError(t, d.SetRef(old, absent))
	run("", "pack-refs", "--all")
	require.ErrorIs(t, d.SetRef(next, absent), storage.ErrReferenceHasChanged)
	require.ErrorIs(t, d.SetRef(next, other), storage.ErrReferenceHasChanged)
	_, err = os.Stat(filepath.Join(dir, name))
	require.ErrorIs(t, err, os.ErrNotExist)
	// A prepared native transaction owns the loose lock even for a packed tip.
	tx := command("", "update-ref", "--stdin")
	tx.Stdin = nil
	in, err := tx.StdinPipe()
	require.NoError(t, err)
	out, err := tx.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, tx.Start())
	defer in.Close()
	_, err = fmt.Fprintf(in, "update %s %s %s\nprepare\n", name, other.Hash(), old.Hash())
	require.NoError(t, err)
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "prepare: ok\n", line)
	require.ErrorIs(t, d.SetRef(next, old), os.ErrExist)
	require.ErrorIs(t, d.CheckAndRemoveRef(old), os.ErrExist)
	_, err = fmt.Fprintln(in, "abort")
	require.NoError(t, err)
	require.NoError(t, in.Close())
	require.NoError(t, tx.Wait())
	require.NoError(t, d.SetRef(next, old))
	lock := filepath.Join(dir, "packed-refs.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0600))
	require.ErrorIs(t, d.PackRefs(), os.ErrExist)
	require.ErrorIs(t, d.CheckAndRemoveRef(next), os.ErrExist)
	require.Equal(t, next.Hash().String(), run("", "rev-parse", name))
	require.NoError(t, os.Remove(lock))
	require.NoError(t, d.CheckAndRemoveRef(next))
	_, err = d.Ref(name)
	require.ErrorIs(t, err, plumbing.ErrReferenceNotFound)
	for range 10 {
		require.NoError(t, d.SetRef(old, nil))
		c := command("", "update-ref", name, other.Hash().String(), old.Hash().String())
		require.NoError(t, c.Start())
		goErr := d.SetRef(next, old)
		nativeErr := c.Wait()
		require.NotEqual(t, goErr == nil, nativeErr == nil)
		want := next
		if goErr != nil {
			require.True(t, errors.Is(goErr, storage.ErrReferenceHasChanged) || os.IsExist(goErr))
			want = other
		}
		require.Equal(t, want.Hash().String(), run("", "rev-parse", name))
	}
}

func TestConcurrentReferenceUpdateAndDelete(t *testing.T) {
	dir := t.TempDir()
	writer, remover := New(osfs.New(dir)), New(osfs.New(dir))
	const name = "refs/heads/topic"
	old := plumbing.NewReferenceFromStrings(name, "1111111111111111111111111111111111111111")
	next := plumbing.NewReferenceFromStrings(name, "2222222222222222222222222222222222222222")
	absent := plumbing.NewHashReference(name, plumbing.ZeroHash)
	for i := range 20 {
		require.NoError(t, writer.SetRef(old, absent))
		if i%2 == 0 {
			require.NoError(t, writer.PackRefs())
		}
		deleted := make(chan error, 1)
		go func() { deleted <- remover.CheckAndRemoveRef(old) }()
		updateErr := writer.SetRef(next, old)
		deleteErr := <-deleted
		got, err := writer.Ref(name)
		if deleteErr == nil {
			require.True(t, errors.Is(updateErr, os.ErrExist) || errors.Is(updateErr, storage.ErrReferenceHasChanged), "update: %v", updateErr)
			require.ErrorIs(t, err, plumbing.ErrReferenceNotFound)
		} else {
			require.True(t, errors.Is(deleteErr, os.ErrExist) || errors.Is(deleteErr, storage.ErrReferenceHasChanged), "delete: %v", deleteErr)
			require.NoError(t, updateErr)
			require.NoError(t, err)
			require.Equal(t, next, got)
			require.NoError(t, remover.CheckAndRemoveRef(next))
		}
	}
}

func TestSetRefZeroOld(t *testing.T) {
	d := New(memfs.New())
	name := plumbing.ReferenceName("refs/heads/x")
	zero := plumbing.NewHashReference(name, plumbing.ZeroHash)
	one := plumbing.NewHashReference(name, plumbing.NewHash("1111111111111111111111111111111111111111"))
	two := plumbing.NewHashReference(name, plumbing.NewHash("2222222222222222222222222222222222222222"))
	require.NoError(t, d.SetRef(one, zero))                                 // absent: create
	require.ErrorIs(t, d.SetRef(two, zero), storage.ErrReferenceHasChanged) // exists: create-only fails
	require.NoError(t, d.SetRef(zero, one))
	require.NoError(t, d.SetRef(two, zero)) // stored zero hash still matches
}
