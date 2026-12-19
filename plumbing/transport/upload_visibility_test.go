package transport

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

func TestUploadPackAllowReachable(t *testing.T) {
	st, tips := benchRepo(t, 3, 1)
	tip, err := object.GetCommit(st, tips[0])
	require.NoError(t, err)
	parent, err := tip.Parent(0)
	require.NoError(t, err)
	private := benchCommit(t, st, 42)
	require.NoError(t, st.SetReference(plumbing.NewHashReference("refs/yona/private", private)))
	cfg, err := st.Config()
	require.NoError(t, err)
	cfg.Raw.Section("uploadpack").SetOption("allowReachableSHA1InWant", "true")
	require.NoError(t, st.SetConfig(cfg))

	var out bytes.Buffer
	opts := &UploadPackRequest{StatelessRPC: true, AdvertiseRefs: true, HideRefs: []string{"refs/yona/"}}
	require.NoError(t, UploadPack(t.Context(), st, nil, ioutil.WriteNopCloser(&out), opts))
	require.Contains(t, out.String(), "allow-reachable-sha1-in-want")
	opts.AdvertiseRefs = false
	fetch := func(h plumbing.Hash) error {
		var req bytes.Buffer
		_, err := pktline.Writef(&req, "want %s\n", h)
		require.NoError(t, err)
		req.WriteString("00000009done\n")
		out.Reset()
		return UploadPack(t.Context(), st, io.NopCloser(&req), ioutil.WriteNopCloser(&out), opts)
	}
	require.NoError(t, fetch(parent.Hash))
	require.Contains(t, out.String(), "PACK")
	require.ErrorContains(t, fetch(private), "not our ref")
	require.NoError(t, st.SetShallow([]plumbing.Hash{parent.Hash}))
	require.ErrorContains(t, fetch(parent.ParentHashes[0]), "not our ref")
}

func TestLazyFetchFromVisibleHistory(t *testing.T) {
	st, tips := benchRepo(t, 3, 1)
	head, err := object.GetCommit(st, tips[0])
	require.NoError(t, err)
	tree, err := head.Tree()
	require.NoError(t, err)
	parent, err := head.Parent(0)
	require.NoError(t, err)
	private := seedObject(t, st, "private")
	require.NoError(t, st.SetReference(plumbing.NewHashReference("refs/yona/private", private)))
	opts := &UploadPackRequest{GitProtocol: "version=2", StatelessRPC: true, HideRefs: []string{"refs/yona/"}, AllowFilter: true}
	var out bytes.Buffer
	serve := func(bad plumbing.Hash, args ...string) error {
		out.Reset()
		return UploadPack(t.Context(), unreadableStorer{st, bad}, v2Request(t, "fetch", nil, args), ioutil.WriteNopCloser(&out), opts)
	}
	blob := "want " + tree.Entries[0].Hash.String()
	require.NoError(t, serve(parent.Hash, blob, "want "+tree.Hash.String(), "done"))
	require.Contains(t, out.String(), "PACK")
	require.NoError(t, serve(plumbing.ZeroHash, blob, "want "+parent.TreeHash.String(), "done"))
	require.Contains(t, out.String(), "PACK")
	require.ErrorContains(t, serve(plumbing.ZeroHash, blob, "want "+private.String(), "have "+private.String(), "done"), "not our ref")
	require.NotContains(t, out.String(), "PACK")
}

func TestUploadPackVisibility(t *testing.T) {
	st := memory.NewStorage()
	secret := benchCommit(t, st, 1)
	public := storeEmptyCommit(t, st)
	cfg, err := st.Config()
	require.NoError(t, err)
	cfg.Raw.Section("transfer").AddOption("hideRefs", "refs/private/")
	cfg.Raw.Section("uploadpack").AddOption("hideRefs", "!refs/private/show")
	require.NoError(t, st.SetConfig(cfg))
	for _, name := range []string{"refs/private/secret", "refs/internal/work"} {
		require.NoError(t, st.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(name), secret)))
	}
	require.NoError(t, st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/private/secret")))
	require.NoError(t, st.SetReference(plumbing.NewHashReference("refs/private/show", public)))
	opts := UploadPackRequest{StatelessRPC: true, AdvertiseRefs: true, HideRefs: []string{"refs/internal/"}, AllowFilter: true}
	var out bytes.Buffer
	serve := func(r io.ReadCloser) error {
		out.Reset()
		return UploadPack(t.Context(), st, r, ioutil.WriteNopCloser(&out), &opts)
	}
	require.NoError(t, serve(nil))
	require.Contains(t, out.String(), "refs/private/show")
	require.Contains(t, out.String(), "filter")
	require.NotContains(t, out.String(), secret.String())
	opts.AdvertiseRefs = false
	var req bytes.Buffer
	_, err = pktline.Writef(&req, "want %s\n", secret)
	require.NoError(t, err)
	req.WriteString("00000009done\n")
	require.ErrorContains(t, serve(io.NopCloser(&req)), "not our ref")
	require.Contains(t, out.String(), "ERR upload-pack:")
	opts.GitProtocol = "version=2"
	require.NoError(t, serve(v2Request(t, "ls-refs", nil, []string{"symrefs", "unborn"})))
	require.NotContains(t, out.String(), "refs/private/secret")
	require.Contains(t, out.String(), "refs/private/show")
	require.NotContains(t, out.String(), secret.String())
	require.ErrorContains(t, serve(v2Request(t, "fetch", nil, []string{"want " + secret.String(), "done"})), "not our ref")
	require.NotContains(t, out.String(), "PACK")
	require.NoError(t, serve(v2Request(t, "fetch", nil, []string{"want " + public.String(), "shallow " + secret.String(), "deepen 2147483647", "done"})))
	require.NotContains(t, out.String(), "unshallow "+secret.String())
}
