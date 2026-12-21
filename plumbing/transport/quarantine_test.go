package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/revfile"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
	"github.com/stretchr/testify/require"
)

func BenchmarkReceiveConnectivity(b *testing.B) {
	dst := memory.NewStorage()
	var tree object.Tree
	for i := range 1000 {
		name := fmt.Sprintf("file%04d", i)
		blob := &plumbing.MemoryObject{}
		blob.SetType(plumbing.BlobObject)
		_, err := blob.Write([]byte(name))
		require.NoError(b, err)
		id, err := dst.SetEncodedObject(blob)
		require.NoError(b, err)
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: id})
	}
	src := memory.NewStorage()
	obj := src.NewEncodedObject()
	require.NoError(b, tree.Encode(obj))
	id, err := src.SetEncodedObject(obj)
	require.NoError(b, err)
	var pack bytes.Buffer
	_, err = packfile.NewEncoder(&pack, src, false).Encode([]plumbing.Hash{id}, 0)
	require.NoError(b, err)
	q := &ReceiveQuarantine{Dir: b.TempDir(), GitDir: b.TempDir(), Fsck: true}
	st, idx, err := q.unpack(b.Context(), dst, &pack)
	require.NoError(b, err)
	defer st.objects.Close()
	cmds := []*packp.Command{{Name: "refs/tags/tree", New: id}}
	b.ReportAllocs()
	for b.Loop() {
		if err := q.check(st, idx, cmds); err != nil {
			b.Fatal(err)
		}
	}
}

func TestReceiveMaxInputSize(t *testing.T) {
	src := memory.NewStorage()
	id := seedObject(t, src, "payload")
	var pack bytes.Buffer
	_, err := packfile.NewEncoder(&pack, src, false).Encode([]plumbing.Hash{id}, 0)
	require.NoError(t, err)
	cmd := &packp.Command{Name: "refs/tags/new", New: id}
	for _, quarantine := range []bool{true, false} {
		for _, limit := range []string{"0", "1k", strconv.Itoa(pack.Len()), strconv.Itoa(pack.Len() - 1), "invalid"} {
			t.Run(fmt.Sprintf("quarantine=%t/limit=%s", quarantine, limit), func(t *testing.T) {
				var dst storage.Storer = memory.NewStorage()
				opts := ReceivePackRequest{StatelessRPC: true}
				if quarantine {
					opts.Quarantine = &ReceiveQuarantine{Dir: t.TempDir(), GitDir: t.TempDir()}
					disk := filesystem.NewStorage(osfs.New(opts.Quarantine.GitDir), cache.NewObjectLRUDefault())
					defer disk.Close()
					dst = disk
				}
				cfg, err := dst.Config()
				require.NoError(t, err)
				cfg.Raw.Section("receive").SetOption("maxInputSize", limit)
				require.NoError(t, dst.SetConfig(cfg))
				called := false
				opts.Hooks.PreReceive = func(context.Context, *PreReceiveInfo) error {
					called = true
					return nil
				}
				var out bytes.Buffer
				req := receivePackBody(t, []*packp.Command{cmd}, pack.Bytes())
				err = ReceivePack(t.Context(), dst, req, ioutil.WriteNopCloser(&out), &opts)
				if limit == "invalid" || limit == strconv.Itoa(pack.Len()-1) {
					require.Error(t, err)
					require.False(t, called)
					if limit != "invalid" {
						require.Contains(t, out.String(), "unpack pack exceeds maximum allowed size")
					}
					_, err = dst.Reference(cmd.Name)
					require.ErrorIs(t, err, plumbing.ErrReferenceNotFound)
					return
				}
				require.NoError(t, err)
				require.True(t, called)
				require.Contains(t, out.String(), "ok refs/tags/new")
			})
		}
	}
}

func TestReceiveConfiguredHiddenRefs(t *testing.T) {
	for _, section := range []string{"transfer", "receive"} {
		st := storageWithConfig(t, "["+section+"]\n hideRefs = refs/private/\n")
		id := seedObject(t, st, "private")
		name := plumbing.ReferenceName("refs/private/hidden")
		require.NoError(t, st.SetReference(plumbing.NewHashReference(name, id)))
		alias := plumbing.ReferenceName("refs/heads/alias")
		require.NoError(t, st.SetReference(plumbing.NewSymbolicReference(alias, name)))
		var adv bytes.Buffer
		require.NoError(t, AdvertiseRefs(t.Context(), st, &adv, ReceivePackService, false, protocol.V0))
		require.NotContains(t, adv.String(), id.String())
		opts := &ReceivePackRequest{StatelessRPC: true, AdvertiseRefs: true}
		adv.Reset()
		require.NoError(t, ReceivePack(t.Context(), st, nil, ioutil.WriteNopCloser(&adv), opts))
		require.NotContains(t, adv.String(), id.String())
		opts.AdvertiseRefs = false
		for _, ref := range []plumbing.ReferenceName{name, alias} {
			req := receivePackRequest(t, []*packp.Command{deleteCmd(ref, id)})
			require.Error(t, ReceivePack(t.Context(), st, req, ioutil.WriteNopCloser(io.Discard), opts))
			_, err := st.Reference(name)
			require.NoError(t, err)
		}
	}
}

func TestReceiveQuarantine(t *testing.T) {
	src := memory.NewStorage()
	id := seedObject(t, src, "test")
	var pack bytes.Buffer
	sum, err := packfile.NewEncoder(&pack, src, false).Encode([]plumbing.Hash{id}, 0)
	require.NoError(t, err)
	cmd := &packp.Command{Name: "refs/tags/new", New: id}
	for _, deny := range []bool{true, false} {
		q := &ReceiveQuarantine{GitDir: t.TempDir(), Dir: t.TempDir()}
		dst := filesystem.NewStorage(osfs.New(q.GitDir), cache.NewObjectLRUDefault())
		defer dst.Close()
		opts := ReceivePackRequest{StatelessRPC: true, Quarantine: q}
		called := false
		opts.Hooks.Update = func(_ context.Context, i *PreReceiveInfo, c *packp.Command) error {
			called = true
			require.NoError(t, i.Storer.HasEncodedObject(c.New))
			require.ErrorIs(t, dst.HasEncodedObject(id), plumbing.ErrObjectNotFound)
			if deny {
				return errors.New("declined")
			}
			return nil
		}
		var out bytes.Buffer
		err := ReceivePack(t.Context(), dst, receivePackBody(t, []*packp.Command{cmd}, pack.Bytes(), capability.Atomic), ioutil.WriteNopCloser(&out), &opts)
		require.True(t, called)
		if deny {
			require.ErrorContains(t, err, "declined")
			require.ErrorIs(t, dst.HasEncodedObject(id), plumbing.ErrObjectNotFound)
			require.Contains(t, out.String(), "ng refs/tags/new declined")
		} else {
			require.NoError(t, err)
			fresh := filesystem.NewStorage(osfs.New(q.GitDir), cache.NewObjectLRUDefault())
			defer fresh.Close()
			require.NoError(t, fresh.HasEncodedObject(id))
			base := filepath.Join(q.GitDir, "objects", "pack", "pack-"+sum.String())
			for _, ext := range []string{".pack", ".rev", ".idx"} {
				require.FileExists(t, base+ext)
			}
			require.Contains(t, out.String(), "ok refs/tags/new")
		}
	}
}

func TestQuarantineReverseIndex(t *testing.T) {
	for _, format := range []formatcfg.ObjectFormat{formatcfg.SHA1, formatcfg.SHA256} {
		t.Run(string(format), func(t *testing.T) {
			src := memory.NewStorage(memory.WithObjectFormat(format))
			ids := []plumbing.Hash{seedObject(t, src, "one"), seedObject(t, src, "two")}
			var pack bytes.Buffer
			sum, err := packfile.NewEncoder(&pack, src, false).Encode(ids, 0)
			require.NoError(t, err)
			q := &ReceiveQuarantine{GitDir: t.TempDir(), Dir: t.TempDir()}
			st, _, err := q.unpack(t.Context(), memory.NewStorage(memory.WithObjectFormat(format)), &pack)
			require.NoError(t, err)
			require.NoError(t, st.objects.Close())
			require.NoError(t, q.migrate(false))
			base := filepath.Join(q.GitDir, "objects", "pack", "pack-"+sum.String())
			data, err := os.ReadFile(base + ".rev")
			require.NoError(t, err)
			positions := make(chan uint32, len(ids))
			require.NoError(t, revfile.Decode(bytes.NewReader(data), int64(len(ids)), sum, positions))
			require.Len(t, positions, len(ids))
			if git, err := exec.LookPath("git"); err == nil {
				dir := t.TempDir()
				run := func(args ...string) {
					t.Helper()
					cmd := exec.CommandContext(t.Context(), git, args...)
					cmd.Dir = dir
					out, err := cmd.CombinedOutput()
					require.NoError(t, err, "%s", out)
				}
				run("init", "--bare", "--template=", "--object-format="+string(format))
				run("verify-pack", base+".idx")
				require.NoError(t, os.Link(base+".pack", filepath.Join(dir, "oracle.pack")))
				run("index-pack", "--rev-index", "oracle.pack")
				want, err := os.ReadFile(filepath.Join(dir, "oracle.rev"))
				require.NoError(t, err)
				require.Equal(t, want, data)
			}
		})
	}
}

func TestReceiveConnectivityBeforeHook(t *testing.T) {
	q := &ReceiveQuarantine{GitDir: t.TempDir(), Dir: t.TempDir()}
	dst := filesystem.NewStorage(osfs.New(q.GitDir), cache.NewObjectLRUDefault())
	defer dst.Close()
	src := memory.NewStorage()
	commit := src.NewEncodedObject()
	commit.SetType(plumbing.CommitObject)
	w, err := commit.Writer()
	require.NoError(t, err)
	_, err = w.Write([]byte("tree " + receivePackTestHash + "\nauthor Test <test@example.org> 1234567890 +0000\ncommitter Test <test@example.org> 1234567890 +0000\n\nmissing tree\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	id, err := src.SetEncodedObject(commit)
	require.NoError(t, err)
	var pack, out bytes.Buffer
	_, err = packfile.NewEncoder(&pack, src, false).Encode([]plumbing.Hash{id}, 0)
	require.NoError(t, err)
	opts := ReceivePackRequest{StatelessRPC: true, Quarantine: q}
	opts.Hooks.PreReceive = func(context.Context, *PreReceiveInfo) error {
		t.Fatal("hook ran before connectivity check")
		return nil
	}
	req := receivePackBody(t, []*packp.Command{{Name: "refs/heads/main", New: id}}, pack.Bytes())
	err = ReceivePack(t.Context(), dst, req, ioutil.WriteNopCloser(&out), &opts)
	require.ErrorIs(t, err, ErrMissingObject)
	require.ErrorIs(t, dst.HasEncodedObject(id), plumbing.ErrObjectNotFound)
}

func TestReceiveHiddenRefs(t *testing.T) {
	q := &ReceiveQuarantine{GitDir: t.TempDir(), Dir: t.TempDir()}
	dst := filesystem.NewStorage(osfs.New(q.GitDir), cache.NewObjectLRUDefault())
	defer dst.Close()
	id := seedObject(t, dst, "private")
	ref := plumbing.ReferenceName("refs/tags/private")
	require.NoError(t, dst.SetReference(plumbing.NewHashReference(ref, id)))
	opts := ReceivePackRequest{StatelessRPC: true, RawAdvertisement: true, AdvertiseRefs: true, GitProtocol: "version=1", Quarantine: q, HideRefs: []string{ref.String()}}
	var out bytes.Buffer
	require.NoError(t, ReceivePack(t.Context(), dst, nil, ioutil.WriteNopCloser(&out), &opts))
	for _, cap := range []string{"version 1", "report-status-v2", "side-band-64k", "push-options", "atomic", "delete-refs", "quiet", "ofs-delta", "object-format=sha1", "agent="} {
		require.Contains(t, out.String(), cap)
	}
	for _, hidden := range []string{"# service", "no-thin", ref.String(), id.String()} {
		require.NotContains(t, out.String(), hidden)
	}
	opts.AdvertiseRefs = false
	req := receivePackRequest(t, []*packp.Command{deleteCmd(ref, id)})
	require.ErrorContains(t, ReceivePack(t.Context(), dst, req, ioutil.WriteNopCloser(&out), &opts), "hidden ref")
	_, err := dst.Reference(ref)
	require.NoError(t, err)
}

func TestQuarantineMigrationOrder(t *testing.T) {
	q := &ReceiveQuarantine{GitDir: t.TempDir(), Dir: t.TempDir()}
	base := filepath.Join(q.Dir, "objects", "pack", "incoming")
	target := filepath.Join(q.GitDir, "objects", "pack", "incoming")
	// Stop migration at the reverse index in each direction.
	require.NoError(t, os.MkdirAll(base+".rev", 0700))
	require.NoError(t, os.WriteFile(base+".pack", nil, 0600))
	require.NoError(t, os.WriteFile(base+".idx", nil, 0600))
	require.ErrorContains(t, q.migrate(false), "invalid quarantine file")
	require.FileExists(t, target+".pack")
	require.NoFileExists(t, target+".idx")

	require.NoError(t, os.Link(base+".idx", target+".idx"))
	require.ErrorContains(t, q.migrate(true), "invalid quarantine file")
	require.NoFileExists(t, target+".idx")
	require.FileExists(t, target+".pack")
}

func TestRecoverPartialPublication(t *testing.T) {
	q := &ReceiveQuarantine{GitDir: t.TempDir(), Dir: t.TempDir()}
	dst := filesystem.NewStorage(osfs.New(q.GitDir), cache.NewObjectLRUDefault())
	defer dst.Close()
	old := seedObject(t, dst, "old")
	next := seedObject(t, dst, "new")
	a, b := plumbing.ReferenceName("refs/tags/a"), plumbing.ReferenceName("refs/tags/b")
	require.NoError(t, dst.SetReference(plumbing.NewHashReference(a, old)))
	require.NoError(t, q.prepare(dst, []*packp.Command{{Name: a, Old: old, New: next}, {Name: b, New: next}}))
	require.NoError(t, dst.SetReference(plumbing.NewHashReference(a, next)))
	dir := filepath.Join(q.Dir, "objects", "pack")
	require.NoError(t, os.MkdirAll(dir, 0700))
	target := filepath.Join(q.GitDir, "objects", "pack")
	require.NoError(t, os.MkdirAll(target, 0700))
	exts := []string{".pack", ".rev", ".idx"}
	for _, ext := range exts {
		for _, name := range []string{"incoming", "existing", "partial", "stale"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name+ext), []byte("data"), 0600))
		}
		require.NoError(t, os.WriteFile(filepath.Join(target, "existing"+ext), []byte("original"), 0600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(target, "stale.rev"), []byte("original"), 0600))
	loose := filepath.Join("objects", next.String()[:2], next.String()[2:])
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(q.Dir, loose)), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(q.Dir, loose), []byte("already present"), 0600))
	require.NoError(t, q.migrate(false))
	for _, ext := range exts {
		require.FileExists(t, filepath.Join(target, "incoming"+ext))
	}
	require.NoError(t, os.Remove(filepath.Join(target, "partial.idx")))
	require.NoError(t, q.Recover(dst))
	require.NoError(t, q.Recover(dst))
	ref, err := dst.Reference(a)
	require.NoError(t, err)
	require.Equal(t, old, ref.Hash())
	for _, ext := range exts {
		require.NoFileExists(t, filepath.Join(target, "incoming"+ext))
		require.NoFileExists(t, filepath.Join(target, "partial"+ext))
		data, err := os.ReadFile(filepath.Join(target, "existing"+ext))
		require.NoError(t, err)
		require.Equal(t, "original", string(data))
	}
	data, err := os.ReadFile(filepath.Join(target, "stale.rev"))
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
	require.FileExists(t, filepath.Join(q.GitDir, loose))
}
