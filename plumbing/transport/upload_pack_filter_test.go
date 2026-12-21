package transport

import (
	"bytes"
	"context"
	"io"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/revwalk"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

const allowFilterConfig = "[uploadpack]\n\tallowFilter = true\n"

func storageWithConfig(t *testing.T, text string) *memory.Storage {
	t.Helper()
	cfg := config.NewConfig()
	require.NoError(t, cfg.Unmarshal([]byte(text)))
	st := memory.NewStorage()
	require.NoError(t, st.SetConfig(cfg))
	return st
}

func TestUploadFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config string
		spec   string
		want   *revwalk.Filter
		err    error
		msg    string
	}{
		{name: "no filter", spec: ""},
		{name: "off by default", spec: "blob:none", err: ErrFilterNotSupported},
		{name: "turned off", config: "[uploadpack]\n\tallowFilter = false\n", spec: "blob:none", err: ErrFilterNotSupported},

		{name: "blob:none", config: allowFilterConfig, spec: "blob:none", want: &revwalk.Filter{OmitBlobs: true}},
		{name: "blob:limit with unit", config: allowFilterConfig, spec: "blob:limit=1k", want: &revwalk.Filter{BlobLimit: 1024}},
		{name: "blob:limit=0", config: allowFilterConfig, spec: "blob:limit=0", want: &revwalk.Filter{OmitBlobs: true}},
		{name: "tree:0", config: allowFilterConfig, spec: "tree:0", want: &revwalk.Filter{OmitTrees: true, OmitBlobs: true}},
		{name: "object:type=commit", config: allowFilterConfig, spec: "object:type=commit", want: &revwalk.Filter{OmitTrees: true, OmitBlobs: true}},
		{name: "object:type=tree", config: allowFilterConfig, spec: "object:type=tree", want: &revwalk.Filter{OmitCommits: true, OmitBlobs: true}},
		{name: "object:type=blob", config: allowFilterConfig, spec: "object:type=blob", want: &revwalk.Filter{OmitCommits: true, OmitTrees: true}},
		{name: "object:type=tag", config: allowFilterConfig, spec: "object:type=tag", want: &revwalk.Filter{OmitCommits: true, OmitTrees: true, OmitBlobs: true}},
		{
			name: "combine omits what any sub-filter omits", config: allowFilterConfig,
			spec: "combine:blob%3Alimit%3D1k+blob:limit=10++object:type=tree",
			want: &revwalk.Filter{OmitCommits: true, OmitBlobs: true, BlobLimit: 10},
		},

		{name: "combine:+ keeps root trees", config: allowFilterConfig, spec: "combine:+", want: &revwalk.Filter{TreeDepth: 1}},
		{name: "combine:+++ keeps root trees", config: allowFilterConfig, spec: "combine:+++", want: &revwalk.Filter{TreeDepth: 1}},
		{name: "tree depth", config: allowFilterConfig, spec: "tree:1", want: &revwalk.Filter{TreeDepth: 1}},
		{name: "strictest tree depth", config: allowFilterConfig, spec: "combine:tree:3+tree:1+tree:2", want: &revwalk.Filter{TreeDepth: 1}},
		{name: "sparse:oid", config: allowFilterConfig, spec: "sparse:oid=main:.sparse", err: ErrFilterNotSupported, msg: "sparse:oid"},

		{
			name: "uploadpackfilter.allow", config: allowFilterConfig + "[uploadpackfilter]\n\tallow = false\n",
			spec: "blob:none", err: ErrFilterNotSupported, msg: "filter 'blob:none' not supported",
		},
		{
			name: "per-filter allow overrides uploadpackfilter.allow", config: allowFilterConfig + "[uploadpackfilter]\n\tallow = false\n[uploadpackfilter \"blob:none\"]\n\tallow = true\n",
			spec: "blob:none", want: &revwalk.Filter{OmitBlobs: true},
		},
		{
			name: "combine itself", config: allowFilterConfig + "[uploadpackfilter \"combine\"]\n\tallow = false\n",
			spec: "combine:blob:none", err: ErrFilterNotSupported, msg: "filter 'combine' not supported",
		},
		{
			name: "combine sub-filters", config: allowFilterConfig + "[uploadpackfilter \"tree\"]\n\tallow = false\n",
			spec: "combine:blob:none+tree:0", err: ErrFilterNotSupported, msg: "filter 'tree' not supported",
		},
		{
			name: "tree maxDepth", config: allowFilterConfig + "[uploadpackfilter \"tree\"]\n\tmaxDepth = 0\n",
			spec: "tree:1", err: ErrFilterNotSupported, msg: "tree filter allows max depth 0, but got 1",
		},
		{
			name: "tree maxDepth allows the tree filter", config: allowFilterConfig + "[uploadpackfilter]\n\tallow = false\n[uploadpackfilter \"tree\"]\n\tmaxDepth = 0\n",
			spec: "tree:0", want: &revwalk.Filter{OmitTrees: true, OmitBlobs: true},
		},
		{
			name: "refused by policy before support", config: allowFilterConfig + "[uploadpackfilter \"sparse:oid\"]\n\tallow = false\n",
			spec: "sparse:oid=main:.sparse", err: ErrFilterNotSupported, msg: "filter 'sparse:oid' not supported",
		},

		{name: "unknown filter", config: allowFilterConfig, spec: "nonsense", msg: "invalid filter-spec 'nonsense'"},
		{name: "bad blob limit", config: allowFilterConfig, spec: "blob:limit=x", msg: "invalid filter-spec 'blob:limit=x'"},
		{name: "bad tree depth", config: allowFilterConfig, spec: "tree:x", msg: "expected 'tree:<depth>'"},
		{name: "auto", config: allowFilterConfig, spec: "auto", msg: "'auto' filter not supported by this command"},
		{name: "sparse:path", config: allowFilterConfig, spec: "sparse:path=x", msg: "sparse:path filters support has been dropped"},
		{name: "bad object type", config: allowFilterConfig, spec: "object:type=foo", msg: "'foo' for 'object:type=<type>' is not a valid object type"},
		{name: "empty combine", config: allowFilterConfig, spec: "combine:", msg: "expected something after combine:"},
		{name: "unescaped sub-filter", config: allowFilterConfig, spec: "combine:blob:none+a~b", msg: "must escape char in sub-filter-spec: '~'"},
		{
			name: "parsed before policy", config: allowFilterConfig + "[uploadpackfilter]\n\tallow = false\n",
			spec: "combine:blob:none+nonsense", msg: "invalid filter-spec 'nonsense'",
		},

		{name: "bad boolean", config: "[uploadpack]\n\tallowFilter = maybe\n", spec: "blob:none", msg: "bad boolean config value 'maybe' for 'uploadpack.allowfilter'"},
		{
			name: "bad maxDepth", config: allowFilterConfig + "[uploadpackfilter \"tree\"]\n\tmaxDepth = deep\n",
			spec: "tree:0", msg: "bad numeric config value 'deep' for 'uploadpackfilter.tree.maxdepth'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := uploadFilter(storageWithConfig(t, tc.config), tc.spec)
			if tc.err == nil && tc.msg == "" {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
				return
			}
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
			require.ErrorContains(t, err, tc.msg)
		})
	}
}

func TestUploadPackSparseFilterRefusal(t *testing.T) {
	t.Parallel()

	st := storageWithConfig(t, allowFilterConfig)
	want := plumbing.NewHash("1111111111111111111111111111111111111111")
	for _, tc := range []struct {
		spec, message string
		wantERR       bool
	}{
		{"sparse:oid=main:.sparse", "filter 'sparse:oid' not supported", true},
		{"sparse:path=x", "sparse:path filters support has been dropped", false},
	} {
		for _, version := range []string{"0", "2"} {
			t.Run("v"+version+"/"+tc.spec, func(t *testing.T) {
				var req io.ReadCloser
				if version == "2" {
					req = v2Request(t, "fetch", nil, []string{"want " + want.String(), "filter " + tc.spec, "done"})
				} else {
					up := packp.UploadRequest{Wants: []plumbing.Hash{want}, Filter: packp.Filter(tc.spec)}
					up.Capabilities.Add(capability.Filter)
					req = io.NopCloser(bytes.NewReader(encodeV1Request(t, &up)))
				}
				var out bytes.Buffer
				err := UploadPack(t.Context(), st, req, ioutil.WriteNopCloser(&out), &UploadPackRequest{
					GitProtocol: "version=" + version, StatelessRPC: true,
				})
				require.EqualError(t, err, tc.message)
				if tc.wantERR {
					require.ErrorIs(t, err, ErrFilterNotSupported)
					var refusal pktline.ErrorLine
					require.NoError(t, refusal.Decode(&out))
					require.Equal(t, tc.message, refusal.Text)
				}
				require.Zero(t, out.Len())
			})
		}
	}
}

func TestFilterAdvertisedOnlyWhenAllowed(t *testing.T) {
	t.Parallel()

	for _, allowed := range []bool{false, true} {
		st := storageWithConfig(t, "")
		if allowed {
			st = storageWithConfig(t, allowFilterConfig)
		}

		var v0 bytes.Buffer
		require.NoError(t, AdvertiseRefs(context.Background(), st, ioutil.WriteNopCloser(&v0), UploadPackService, false, protocol.V0))
		require.Equal(t, allowed, bytes.Contains(v0.Bytes(), []byte(" filter")), "upload-pack v0 advertisement: %q", v0.String())

		var push bytes.Buffer
		require.NoError(t, AdvertiseRefs(context.Background(), st, ioutil.WriteNopCloser(&push), ReceivePackService, false, protocol.V0))
		require.NotContains(t, push.String(), "filter", "receive-pack never filters")

		var v2 bytes.Buffer
		require.NoError(t, AdvertiseCapabilities(context.Background(), st, &v2, UploadPackService))
		if allowed {
			require.Contains(t, v2.String(), "fetch=shallow wait-for-done filter\n")
		} else {
			require.Contains(t, v2.String(), "fetch=shallow wait-for-done\n")
		}
	}
}

func FuzzParseFilterSpec(f *testing.F) {
	for _, seed := range []string{
		"blob:none", "blob:limit=1k", "tree:0", "tree:3", "object:type=tag",
		"sparse:oid=main:.sparse", "combine:blob%3Alimit%3D1k+tree:1++object:type=tree",
		"combine:combine%3Ablob%253Anone", "combine:", "combine:a~b", "blob:limit=18446744073709551615",
	} {
		f.Add(seed)
	}
	allowAll := filterPolicy{allow: true, fallback: true, treeMaxDepth: math.MaxUint64}

	f.Fuzz(func(t *testing.T, spec string) {
		parsed, err := parseFilterSpec(spec)
		if err != nil {
			return
		}
		require.NoError(t, allowAll.check(parsed))
		filter, err := parsed.revlistFilter()
		if err != nil {
			require.ErrorIs(t, err, ErrFilterNotSupported)
			return
		}
		require.GreaterOrEqual(t, filter.BlobLimit, int64(0))
	})
}
