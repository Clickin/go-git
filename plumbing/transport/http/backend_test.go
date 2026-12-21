package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/require"

	internalhttp "github.com/go-git/go-git/v6/internal/server/http"
	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/memory"
)

// run executes a git (or other) command in the given dir and fails the test on error.
// Output is captured for diagnostics.
func run(t testing.TB, dir, name string, args ...string) {
	t.Helper()
	cmd := gitenv.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s %v failed in %s: %s", name, args, dir, string(out))
}

// runV2 is like run but forces GIT_PROTOCOL=version=2. This ensures the git CLI
// uses (and the test exercises) the v2 paths on our server. Without this, the test
// could pass even if the v2 wire protocol was broken (as happened with manual
// tests that had history and triggered haves+ready negotiation).
func runV2(t testing.TB, dir, name string, args ...string) {
	t.Helper()
	cmd := gitenv.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Env, "GIT_PROTOCOL=version=2")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s %v failed in %s: %s", name, args, dir, string(out))
}

// requireGitV2 skips the test unless the git CLI in PATH supports protocol v2
// (introduced in git 2.18). Against older clients the GIT_PROTOCOL=version=2
// hint is ignored and the wire silently falls back to v0, so these v2 e2e tests
// would not exercise what they claim to.
func requireGitV2(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git CLI not found in PATH; required for e2e")
	}
	fields := strings.Fields(gitOut(t, t.TempDir(), "version")) // e.g. "git version 2.39.2"
	if len(fields) < 3 {
		t.Skipf("cannot parse git version %q", strings.Join(fields, " "))
	}
	parts := strings.SplitN(fields[2], ".", 3)
	major, errMaj := strconv.Atoi(parts[0])
	minor := 0
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	if errMaj != nil || major < 2 || (major == 2 && minor < 18) {
		t.Skipf("git %s does not support protocol v2 (need >= 2.18)", fields[2])
	}
}

// setupGoGitBackendServer starts an HTTP server using go-git's internal backend
// (no cgi, no git-http-backend) serving a filesystem loader rooted at tmp.
// The bare repo "testrepo.git" is first created and seeded using the git CLI
// (as required) so that git CLI clients can speak real protocol (v2 for upload-pack)
// against our server implementation.
func setupGoGitBackendServer(t testing.TB) (baseURL, repoName string) {
	t.Helper()

	tmp := t.TempDir()
	repoName = "testrepo.git"
	repoDir := filepath.Join(tmp, repoName)
	require.NoError(t, os.MkdirAll(repoDir, 0o755))

	// Seed with git CLI (init, commit, push to bare) — exercises git CLI + our server later.
	run(t, tmp, "git", "init", "--bare", repoName)
	// Pin the bare repo's default branch to main regardless of the ambient
	// init.defaultBranch (CI may default to master); otherwise its HEAD dangles
	// at a branch we never push and clients can't resolve the default branch.
	run(t, repoDir, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	run(t, repoDir, "git", "config", "http.receivepack", "true")
	run(t, repoDir, "git", "config", "http.uploadpack", "true")

	work := filepath.Join(tmp, "work")
	require.NoError(t, os.MkdirAll(work, 0o755))
	run(t, work, "git", "init")
	// "git init -b" needs git >= 2.28; symbolic-ref sets the initial branch on
	// any version (the test already requires v2 via requireGitV2, i.e. >= 2.18).
	run(t, work, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	run(t, work, "git", "config", "user.name", "tester")
	run(t, work, "git", "config", "user.email", "tester@test")
	require.NoError(t, os.WriteFile(filepath.Join(work, "README.md"), []byte("hello from go-git backend e2e test\n"), 0o644))
	run(t, work, "git", "add", "README.md")
	run(t, work, "git", "commit", "-m", "initial")
	run(t, work, "git", "remote", "add", "origin", "file://"+repoDir)
	run(t, work, "git", "push", "-u", "origin", "main")

	// Serve using go-git's backend. Loader base is tmp so that /testrepo.git resolves.
	loader := transport.NewFilesystemLoader(osfs.New(tmp), false)
	srv, err := internalhttp.FromLoader(loader)
	require.NoError(t, err)
	ep, err := srv.Start()
	require.NoError(t, err)

	t.Cleanup(func() { _ = srv.Close() })

	return ep, repoName
}

// TestBackend_HTTP_E2E_ClonePullPush tests cloning, pull and push using the
// HTTP transport against go-git's own backend server (explicitly not cgi-bin).
// The repo is created/seeded/operated with the git CLI (as required).
// git CLI operations explicitly force GIT_PROTOCOL=version=2 (via runV2) so that
// this test actually exercises the v2 wire protocol on the server and would catch
// bugs like the previous "packfile after ready" negotiation issues.
// The go-git HTTP transport is exercised here via the low-level Session using the
// classic (v0/v1) format; the go-git v2 client path has its own end-to-end
// coverage in TestBackend_HTTP_V2_GoGitClient.
func TestBackend_HTTP_E2E_ClonePullPush(t *testing.T) {
	t.Parallel()

	requireGitV2(t)

	base, name := setupGoGitBackendServer(t)
	authed := fmt.Sprintf("http://u:p@%s/%s", strings.TrimPrefix(base, "http://"), name)
	pu, err := url.Parse(authed)
	require.NoError(t, err)

	cloneCLI := t.TempDir()
	runV2(t, cloneCLI, "git", "clone", authed, "cloned")
	// Force a main branch for subsequent ops (git may default to master in the worktree).
	run(t, filepath.Join(cloneCLI, "cloned"), "git", "branch", "-M", "main")

	// Verify objects arrived (pack present after v2 fetch).
	packGlob := filepath.Join(cloneCLI, "cloned", ".git", "objects", "pack", "pack-*.pack")
	matches, _ := filepath.Glob(packGlob)
	require.NotEmpty(t, matches, "v2 fetch via git CLI should have produced a pack")

	workDir := filepath.Join(cloneCLI, "cloned")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "from-cli.txt"), []byte("from cli over http\n"), 0o644))
	run(t, workDir, "git", "add", "from-cli.txt")
	run(t, workDir, "git", "commit", "-m", "cli push test")
	// Force auth header (git can be picky with userinfo on POST to custom backends).
	runV2(t, workDir, "git", "-c", "http.extraHeader=Authorization: Basic dTpw", "push", "--force", authed, "HEAD:main")

	// Note: we do not set Protocol: V2 here because the go-git client does not yet
	// implement the v2 send path (command=fetch etc.). These low-level calls use
	// the classic format (no Git-Protocol header -> v0 on server). The v2 server
	// implementation is exercised (and would fail the test if broken) by the
	// forced-v2 git CLI calls above and below.
	tr := NewTransport(Options{})
	sess, err := tr.Handshake(context.Background(), &transport.Request{
		URL:     pu,
		Command: transport.UploadPackService,
	})
	require.NoError(t, err)
	defer sess.Close()

	refs, err := sess.GetRemoteRefs(context.Background(), nil)
	require.NoError(t, err)
	require.NotEmpty(t, refs.References)

	var want plumbing.Hash
	for _, r := range refs.References {
		if r.Name() == "refs/heads/main" {
			want = r.Hash()
			break
		}
	}
	require.False(t, want.IsZero())

	st := memory.NewStorage()
	require.NoError(t, sess.Fetch(context.Background(), st, &transport.FetchRequest{Wants: []plumbing.Hash{want}}))

	// Verify by decoding the tip commit/tree (Fetch populates objects; no ref update at this layer).
	cobj, err := st.EncodedObject(plumbing.CommitObject, want)
	require.NoError(t, err)
	c, err := object.DecodeCommit(st, cobj)
	require.NoError(t, err)
	tobj, err := st.EncodedObject(plumbing.TreeObject, c.TreeHash)
	require.NoError(t, err)
	trr, err := object.DecodeTree(st, tobj)
	require.NoError(t, err)
	found := false
	for _, e := range trr.Entries {
		if e.Name == "README.md" || e.Name == "from-cli.txt" {
			found = true
			break
		}
	}
	require.True(t, found, "go-git http transport fetch should have delivered objects from server")

	sess3, err := tr.Handshake(context.Background(), &transport.Request{URL: pu, Command: transport.UploadPackService})
	require.NoError(t, err)
	refs3, err := sess3.GetRemoteRefs(context.Background(), nil)
	require.NoError(t, err)
	var tip3 plumbing.Hash
	for _, r := range refs3.References {
		if r.Name() == "refs/heads/main" {
			tip3 = r.Hash()
			break
		}
	}
	require.False(t, tip3.IsZero())
	st3 := memory.NewStorage()
	require.NoError(t, sess3.Fetch(context.Background(), st3, &transport.FetchRequest{Wants: []plumbing.Hash{tip3}}))
	sess3.Close()

	// Confirm the blob added by the CLI push is reachable in the newly fetched objects.
	cobj3, err := st3.EncodedObject(plumbing.CommitObject, tip3)
	require.NoError(t, err)
	c3, err := object.DecodeCommit(st3, cobj3)
	require.NoError(t, err)
	tobj3, err := st3.EncodedObject(plumbing.TreeObject, c3.TreeHash)
	require.NoError(t, err)
	t3, err := object.DecodeTree(st3, tobj3)
	require.NoError(t, err)
	foundCLI := false
	for _, e := range t3.Entries {
		if e.Name == "from-cli.txt" {
			foundCLI = true
			break
		}
	}
	require.True(t, foundCLI, "go-git http transport fetch after push should see the object added by CLI push")

	// Also do a git CLI pull (using the http transport under the covers) to keep the workdir in sync.
	// This pull has local history (from clone + prior ops), so the client will send haves,
	// exercising the v2 acks/ready + delim + packfile path that was previously buggy.
	runV2(t, workDir, "git", "-c", "http.extraHeader=Authorization: Basic dTpw", "pull", "--ff-only", authed, "main")

	// Success: git CLI (v2 ls-refs/fetch + receive-pack) + go-git HTTP transport (fetch for clone + post-push pull)
	// against a pure go-git backend server (no cgi).
}

// gitOut runs a git command and returns its trimmed combined output, failing on error.
func gitOut(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := gitenv.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, out)
	return strings.TrimSpace(string(out))
}

func TestBackend_HTTP_AtomicPush(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git CLI not found in PATH; required for e2e")
	}

	work := t.TempDir()
	run(t, work, "git", "init")
	run(t, work, "git", "commit", "--allow-empty", "-m", "first")
	run(t, work, "git", "commit", "--allow-empty", "-m", "second")
	first := gitOut(t, work, "rev-parse", "HEAD^")
	second := gitOut(t, work, "rev-parse", "HEAD")
	bare := t.TempDir()
	run(t, bare, "git", "init", "--bare")
	base, name := setupGoGitBackendServer(t)
	httpURL := base + "/" + name
	run(t, work, "git", "config", "http.extraHeader", "Authorization: Basic dTpw")

	for _, remote := range []string{bare, httpURL} {
		push := gitenv.Command("git", "push", remote, "HEAD^:refs/heads/a", "HEAD^:refs/heads/b", "HEAD:refs/tags/t")
		push.Dir = work
		push.Env = append(push.Env, "GIT_TRACE_PACKET=1")
		trace, err := push.CombinedOutput()
		require.NoError(t, err, "%s", trace)
		require.Regexp(t, `refs/heads/a[^\n]*side-band-64k`, string(trace))
		before := gitOut(t, work, "ls-remote", "--refs", remote)
		require.Contains(t, before, second+"\trefs/tags/t")
		for _, ref := range []string{"refs/heads/a", "refs/heads/b"} {
			require.Contains(t, before, first+"\t"+ref)
		}

		// The files backend cannot create both a ref and a directory at z.
		cmd := gitenv.Command("git", "push", "--porcelain", "--atomic", remote,
			"HEAD:refs/heads/a", "HEAD:refs/heads/z", "HEAD:refs/heads/z/sub")
		cmd.Dir = work
		cmd.Env = append(cmd.Env, "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		for _, ref := range []string{"a", "z", "z/sub"} {
			require.Contains(t, string(out), "!\tHEAD:refs/heads/"+ref+"\t[remote rejected] (atomic transaction failed)")
		}
		require.Equal(t, before, gitOut(t, work, "ls-remote", "--refs", remote))
	}

	// Bypass send-pack's advertised IDs to submit the same stale delete to both servers.
	var body bytes.Buffer
	zero := strings.Repeat("0", 40)
	_, err := pktline.Writef(&body, "%s %s refs/heads/a\x00report-status atomic\n", first, zero)
	require.NoError(t, err)
	_, err = pktline.Writef(&body, "%s %s refs/heads/b\n", second, zero)
	require.NoError(t, err)
	require.NoError(t, pktline.WriteFlush(&body))
	native := gitenv.Command("git", "receive-pack", "--stateless-rpc", bare)
	native.Stdin = bytes.NewReader(body.Bytes())
	want, err := native.Output()
	require.NoError(t, err)
	require.Equal(t, 2, bytes.Count(want, []byte("atomic transaction failed\n")))

	req, err := http.NewRequest(http.MethodPost, httpURL+"/git-receive-pack", &body)
	require.NoError(t, err)
	req.SetBasicAuth("u", "p")
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
	for _, remote := range []string{bare, httpURL} {
		refs := gitOut(t, work, "ls-remote", "--refs", remote)
		for _, ref := range []string{"refs/heads/a", "refs/heads/b"} {
			require.Contains(t, refs, first+"\t"+ref)
		}
	}
}

// TestBackend_HTTP_E2E_ShallowClone verifies that a real git CLI "clone --depth 1"
// over protocols v0 and v2 against the go-git backend produces a properly
// shallow clone, bounded to the tip. Over v2 the server's shallow-info section
// must be framed correctly (before the packfile). Over v0 the client first
// sends a request that ends after its deepen, and takes anything after the
// shallow list as an error.
func TestBackend_HTTP_E2E_ShallowClone(t *testing.T) {
	t.Parallel()

	requireGitV2(t)

	tmp := t.TempDir()
	repoName := "shallowrepo.git"
	repoDir := filepath.Join(tmp, repoName)
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	run(t, tmp, "git", "init", "--bare", repoName)
	run(t, repoDir, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	run(t, repoDir, "git", "config", "http.uploadpack", "true")

	work := filepath.Join(tmp, "work")
	require.NoError(t, os.MkdirAll(work, 0o755))
	run(t, work, "git", "init")
	// "git init -b" needs git >= 2.28; symbolic-ref sets the initial branch on
	// any version (the test already requires v2 via requireGitV2, i.e. >= 2.18).
	run(t, work, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	run(t, work, "git", "config", "user.name", "tester")
	run(t, work, "git", "config", "user.email", "tester@test")
	for i := 1; i <= 3; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(work, "f.txt"), fmt.Appendf(nil, "commit %d\n", i), 0o644))
		run(t, work, "git", "add", "f.txt")
		run(t, work, "git", "commit", "-m", fmt.Sprintf("c%d", i))
	}
	run(t, work, "git", "remote", "add", "origin", "file://"+repoDir)
	run(t, work, "git", "push", "-u", "origin", "main")

	loader := transport.NewFilesystemLoader(osfs.New(tmp), false)
	srv, err := internalhttp.FromLoader(loader)
	require.NoError(t, err)
	ep, err := srv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	authed := fmt.Sprintf("http://u:p@%s/%s", strings.TrimPrefix(ep, "http://"), repoName)

	parent := gitOut(t, work, "rev-parse", "HEAD~1")
	for _, version := range []string{"0", "2"} {
		t.Run("protocol v"+version, func(t *testing.T) {
			t.Parallel()
			cloneDir := t.TempDir()
			runV2(t, cloneDir, "git", "-c", "protocol.version="+version, "clone", "--depth", "1", authed, "shallow")
			cloned := filepath.Join(cloneDir, "shallow")

			// The clone is grafted shallow: rev-list stops at the tip.
			require.FileExists(t, filepath.Join(cloned, ".git", "shallow"))
			require.Equal(t, "1", gitOut(t, cloned, "rev-list", "--count", "HEAD"),
				"a --depth 1 clone must graft the tip as shallow")

			// Bounding: the parent commit's objects were never transferred
			// (the pack is truncated to the boundary, not merely grafted).
			// This one asserts a failure, so the isolation matters more here
			// than elsewhere: a git that failed because it could not read the
			// machine's config would satisfy the assertion while saying
			// nothing about the object.
			catFile := gitenv.Command("git", "cat-file", "-e", parent)
			catFile.Dir = cloned
			require.Error(t, catFile.Run(), "parent commit %s must be absent from a bounded --depth 1 clone", parent)
		})
	}
}

// TestBackend_HTTP_E2E_PartialClone checks that a git CLI partial clone over
// protocols v0 and v2 receives from the go-git backend the objects native
// upload-pack sends for the same filter, and that a blobless clone over v2
// then fetches the blobs its checkout needs from the backend, which must send
// a wanted blob even though the request carries the blob:none filter.
func TestBackend_HTTP_E2E_PartialClone(t *testing.T) {
	t.Parallel()

	requireGitV2(t)

	tmp := t.TempDir()
	repoName := "partial.git"
	repoDir := filepath.Join(tmp, repoName)
	work := filepath.Join(tmp, "work")
	require.NoError(t, os.MkdirAll(filepath.Join(work, "dir"), 0o755))
	run(t, work, "git", "init")
	run(t, work, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	run(t, work, "git", "config", "user.name", "tester")
	run(t, work, "git", "config", "user.email", "tester@test")
	for i := 1; i <= 2; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(work, "small"), fmt.Appendf(nil, "small %d\n", i), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(work, "big"), []byte(strings.Repeat(strconv.Itoa(i), 3000)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(work, "dir", "deep"), fmt.Appendf(nil, "deep %d\n", i), 0o644))
		run(t, work, "git", "add", ".")
		run(t, work, "git", "commit", "-m", fmt.Sprintf("c%d", i))
	}
	run(t, tmp, "git", "clone", "--bare", work, repoName)
	run(t, repoDir, "git", "config", "uploadpack.allowFilter", "true")

	loader := transport.NewFilesystemLoader(osfs.New(tmp), false)
	srv, err := internalhttp.FromLoader(loader)
	require.NoError(t, err)
	ep, err := srv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	authed := fmt.Sprintf("http://u:p@%s/%s", strings.TrimPrefix(ep, "http://"), repoName)

	run(t, repoDir, "git", "config", "uploadpackfilter.tree.allow", "false")
	for _, version := range []string{"0", "2"} {
		t.Run("refusal v"+version, func(t *testing.T) {
			for _, url := range []string{"file://" + repoDir, authed} {
				cmd := gitenv.Command("git", "-c", "protocol.version="+version, "clone", "--bare", "--filter=tree:0", url, "denied.git")
				cmd.Dir = t.TempDir()
				cmd.Env = append(cmd.Env, "LC_ALL=C")
				out, err := cmd.CombinedOutput()
				require.Error(t, err)
				require.Contains(t, string(out), "remote error: filter 'tree' not supported")
			}
		})
	}
	run(t, repoDir, "git", "config", "--unset", "uploadpackfilter.tree.allow")

	for _, version := range []string{"0", "2"} {
		for _, filter := range []string{"blob:none", "blob:limit=1k", "tree:0", "tree:1", "tree:2", "object:type=commit", "combine:tree:2+blob:none"} {
			t.Run("protocol v"+version+"/"+filter, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				clone := func(name, url string) string {
					run(t, dir, "git", "-c", "protocol.version="+version, "clone", "--bare", "--filter="+filter, url, name)
					list := gitenv.Command("git", "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
					list.Dir = filepath.Join(dir, name)
					out, err := list.Output()
					require.NoError(t, err)
					return string(out)
				}
				native := clone("native.git", "file://"+repoDir)
				require.Equal(t, native, clone("gogit.git", authed))
			})
		}
	}

	// Only over v2: over v0 the client wants a blob only if the server
	// advertises allow-reachable-sha1-in-want or the like, so a blobless
	// checkout fails against native upload-pack too without that setting.
	dir := t.TempDir()
	runV2(t, dir, "git", "-c", "protocol.version=2", "clone", "--filter=blob:none", authed, "blobless")
	cloned := filepath.Join(dir, "blobless")
	require.Contains(t, gitOut(t, cloned, "rev-list", "--objects", "--missing=print", "--all"),
		"?"+gitOut(t, work, "rev-parse", "HEAD~1:big"), "the clone must leave out the blobs its checkout does not need")
	require.Equal(t, strings.Repeat("2", 3000), gitOut(t, cloned, "show", "HEAD:big"))
	require.Equal(t, "", gitOut(t, cloned, "status", "--porcelain"))
}
