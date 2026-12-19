package transport

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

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
	require.NoError(t, serve(v2Request(t, "ls-refs", nil, []string{"symrefs"})))
	require.Contains(t, out.String(), "refs/private/show")
	require.NotContains(t, out.String(), secret.String())
	require.ErrorContains(t, serve(v2Request(t, "fetch", nil, []string{"want " + secret.String(), "done"})), "not our ref")
	require.NotContains(t, out.String(), "PACK")
	require.NoError(t, serve(v2Request(t, "fetch", nil, []string{"want " + public.String(), "shallow " + secret.String(), "deepen 2147483647", "done"})))
	require.NotContains(t, out.String(), "unshallow "+secret.String())
}
