package revlist

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/revwalk"
	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

func (s *RevListSuite) TestFilteredObjectsMatchesGit() {
	sto, gitDir := s.edgeFixture()
	t := s.T()

	big := strings.Repeat("x", 3000)
	deepBlob := testMakeBlob(t, sto, "deep\n")
	deep := testMakeTree(t, sto, []object.TreeEntry{
		{Name: "f", Mode: filemode.Regular, Hash: deepBlob},
	})
	dir := testMakeTree(t, sto, []object.TreeEntry{{Name: "e", Mode: filemode.Dir, Hash: deep}})
	bigBlob := testMakeBlob(t, sto, big)
	first := testMakeCommit(t, sto, testMakeTree(t, sto, []object.TreeEntry{
		{Name: "a", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, "a\n")},
		{Name: "big", Mode: filemode.Regular, Hash: bigBlob},
		{Name: "d", Mode: filemode.Dir, Hash: dir},
	}))
	second := testMakeCommit(t, sto, testMakeTree(t, sto, []object.TreeEntry{
		{Name: "a", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, "a2\n")},
		{Name: "big", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, big+"y")},
		{Name: "d", Mode: filemode.Dir, Hash: dir},
	}), first)
	third := testMakeCommit(t, sto, testMakeTree(t, sto, []object.TreeEntry{
		{Name: "a", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, "a2\n")},
		{Name: "big", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, big+"y")},
		{Name: "d", Mode: filemode.Dir, Hash: dir},
		{Name: "new", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, "new\n")},
		// Visit the same subtree at d/e first, then one level closer to the root.
		{Name: "z", Mode: filemode.Dir, Hash: deep},
	}), second)
	tag := testMakeTag(t, sto, second)

	filters := []struct {
		spec   string
		filter revwalk.Filter
	}{
		{"blob:none", revwalk.Filter{OmitBlobs: true}},
		{"blob:limit=1k", revwalk.Filter{BlobLimit: 1024}},
		{"blob:limit=3000", revwalk.Filter{BlobLimit: 3000}},
		{"blob:limit=3001", revwalk.Filter{BlobLimit: 3001}},
		{"tree:0", revwalk.Filter{OmitTrees: true, OmitBlobs: true}},
		{"tree:1", revwalk.Filter{TreeDepth: 1}},
		{"tree:2", revwalk.Filter{TreeDepth: 2}},
		{"tree:3", revwalk.Filter{TreeDepth: 3}},
		{"combine:tree:3+blob:limit=1k", revwalk.Filter{TreeDepth: 3, BlobLimit: 1024}},
		{"combine:tree:2+tree:3", revwalk.Filter{TreeDepth: 2}},
		{"combine:tree:2+blob:none", revwalk.Filter{TreeDepth: 2, OmitBlobs: true}},
		{"object:type=tree", revwalk.Filter{OmitCommits: true, OmitBlobs: true}},
		{"object:type=blob", revwalk.Filter{OmitCommits: true, OmitTrees: true}},
		{"object:type=tag", revwalk.Filter{OmitCommits: true, OmitTrees: true, OmitBlobs: true}},
	}
	requests := []struct {
		name         string
		wants, haves []plumbing.Hash
	}{
		{"clone", []plumbing.Hash{third}, nil},
		{"fetch", []plumbing.Hash{third}, []plumbing.Hash{first}},
		{"given objects", []plumbing.Hash{bigBlob, dir, first}, nil},
		{"tree before children", []plumbing.Hash{dir, deep, deepBlob}, nil},
		{"tag", []plumbing.Hash{tag}, nil},
	}

	for _, f := range filters {
		for _, r := range requests {
			s.Run(f.spec+"/"+r.name, func() {
				got, err := revwalk.Objects(sto, r.wants, r.haves, nil, f.filter)
				s.Require().NoError(err)
				gotSet := make(map[plumbing.Hash]bool, len(got))
				for _, h := range got {
					gotSet[h] = true
				}
				s.Len(got, len(gotSet), "the walk must not return duplicates")
				s.Equal(gitRevListFiltered(s, gitDir, f.spec, r.wants, r.haves), gotSet)
			})
		}
	}
}

func (s *RevListSuite) TestFilteredObjectsReadsNoTreeWhenOmittingTreesAndBlobs() {
	sto, _ := s.edgeFixture()
	t := s.T()

	tree := testMakeTree(t, sto, []object.TreeEntry{
		{Name: "a", Mode: filemode.Regular, Hash: testMakeBlob(t, sto, "a\n")},
	})
	commit := testMakeCommit(t, sto, tree)
	counting := &treeReadCounter{EncodedObjectStorer: sto}

	got, err := revwalk.Objects(counting, []plumbing.Hash{commit}, nil, nil, revwalk.Filter{OmitTrees: true, OmitBlobs: true})
	s.Require().NoError(err)
	s.Equal([]plumbing.Hash{commit}, got)
	s.Zero(counting.treeReads, "a treeless walk must not read trees")
}

func (s *RevListSuite) TestFilteredObjectsIgnoresObjectWalker() {
	sto := &delegatedObjectStorer{EncodedObjectStorer: s.Storer}
	want := plumbing.NewHash(secondCommit)

	_, err := revwalk.Objects(sto, []plumbing.Hash{want}, nil, nil, revwalk.Filter{OmitBlobs: true})
	s.Require().NoError(err)
	s.False(sto.called, "a walker that cannot filter must not answer a filtered walk")
}

type treeReadCounter struct {
	storer.EncodedObjectStorer
	treeReads int
}

func (c *treeReadCounter) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	o, err := c.EncodedObjectStorer.EncodedObject(t, h)
	if err == nil && o.Type() == plumbing.TreeObject {
		c.treeReads++
	}
	return o, err
}

func testMakeTag(t *testing.T, s storer.EncodedObjectStorer, target plumbing.Hash) plumbing.Hash {
	t.Helper()
	tag := &object.Tag{
		Name:       "v1",
		Tagger:     object.Signature{Name: "Test", Email: "t@t.com"},
		Message:    "tag\n",
		TargetType: plumbing.CommitObject,
		Target:     target,
	}
	obj := s.NewEncodedObject()
	require.NoError(t, tag.Encode(obj))
	hash, err := s.SetEncodedObject(obj)
	require.NoError(t, err)
	return hash
}

// gitRevListFiltered returns the objects git rev-list --objects --filter
// lists for wants ^haves.
func gitRevListFiltered(s *RevListSuite, gitDir, spec string, wants, haves []plumbing.Hash) map[plumbing.Hash]bool {
	args := make([]string, 0, 5+len(wants)+len(haves))
	args = append(args, "--git-dir", gitDir, "rev-list", "--objects", "--filter="+spec)
	for _, h := range wants {
		args = append(args, h.String())
	}
	for _, h := range haves {
		args = append(args, "^"+h.String())
	}
	out, err := gitenv.Command("git", args...).CombinedOutput()
	s.Require().NoError(err, string(out))

	set := make(map[plumbing.Hash]bool)
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			set[plumbing.NewHash(fields[0])] = true
		}
	}
	return set
}
