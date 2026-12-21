package revfile

import (
	"bytes"
	"crypto"
	"encoding/hex"
	"fmt"
	"io"
	"testing"

	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
)

func BenchmarkEncode(b *testing.B) {
	var w idxfile.Writer
	for i := range 10000 {
		h := plumbing.NewHash(fmt.Sprintf("%08x%032x", uint32(i+1)*2654435761, 0))
		w.Add(h, uint64(12+i*100), 0)
	}
	require.NoError(b, w.OnFooter(plumbing.ZeroHash))
	idx, err := w.Index()
	require.NoError(b, err)

	h := hash.New(crypto.SHA1)
	b.ReportAllocs()
	for b.Loop() {
		if err := Encode(io.Discard, h, idx); err != nil {
			b.Fatal(err)
		}
	}
}

func TestEncode(t *testing.T) {
	t.Parallel()

	fixture := fixtures.ByTag("packfile").ByObjectFormat("sha256").One()
	idxf, err := fixture.Idx()
	require.NoError(t, err)
	require.NotNil(t, idxf)

	idx := idxfile.NewMemoryIndex(crypto.SHA256.Size())
	idec := idxfile.NewDecoder(idxf, hash.New(crypto.SHA256))
	err = idec.Decode(idx)
	require.NoError(t, err)

	tests := []struct {
		name   string
		writer *bytes.Buffer
		idx    *idxfile.MemoryIndex
		want   string
	}{
		{
			name:   "nil writer",
			writer: nil,
			idx:    idx,
			want:   "nil writer",
		},
		{
			name:   "nil index",
			writer: &bytes.Buffer{},
			idx:    nil,
			want:   "nil index",
		},
		{
			name:   "valid encoding",
			writer: &bytes.Buffer{},
			idx:    idx,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := hash.New(crypto.SHA256)

			err := Encode(tc.writer, h, tc.idx)
			if tc.want != "" {
				assert.EqualError(t, err, tc.want)
			} else {
				require.NoError(t, err)

				revf, err := fixture.Rev()
				require.NoError(t, err)
				content, err := io.ReadAll(revf)
				require.NoError(t, err)

				// Ensure the produced rev file is byte-identical to
				// the one in the fixture.
				assert.Equal(t, content, tc.writer.Bytes())
			}
		})
	}
}

func TestEncodeGitReverseIndex(t *testing.T) {
	t.Parallel()

	// git index-pack --rev-index on empty packs and packs of blobs "1\n", "2\n", "3\n".
	// Widening offsets without changing their order must produce the same .rev.
	for _, tc := range []struct {
		name             string
		algorithm        crypto.Hash
		offsets          []uint64
		headerAndEntries string
		pack             string
		checksum         string
	}{
		{
			"empty SHA-1", crypto.SHA1, nil,
			"524944580000000100000001",
			"029d08823bd8a8eab510ad6ac75c823cfd3ed31e",
			"40b9592f994ac6cb65e6dc8dc37ffcb9eb85f473",
		},
		{
			"empty SHA-256", crypto.SHA256, nil,
			"524944580000000100000002",
			"7ed890d8a45760f3eecf73045b1d1047085af4776dc683d78eac82203df1993f",
			"efb3fa70851f2ab4a4d5561a112bc11d790be4af0e85da8d566f802c7a5e2e15",
		},
		{
			"large offsets SHA-1", crypto.SHA1, []uint64{1 << 32, 1 << 31, 12},
			"524944580000000100000001000000020000000100000000",
			"9f52e489ab127d6df358a2f6ff8ca485b9a2ac99",
			"0a829bcd247104cdc524bb32bc841283a115398b",
		},
		{
			"large offsets SHA-256", crypto.SHA256, []uint64{1 << 31, 12, 1 << 32},
			"524944580000000100000002000000010000000000000002",
			"32906bd6a37fd13d899acb97a59e6c4490427181b1bb61cb00088203eb9efbdd",
			"f7140cf9b2d179140eff2aba4e57ee008429f537d1b473bf496b0a5798325ac2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := tc.algorithm.Size()
			var w idxfile.Writer
			for i, offset := range tc.offsets {
				w.Add(plumbing.NewHash(fmt.Sprintf("%0*x", 2*size, i+1)), offset, 0)
			}
			require.NoError(t, w.OnFooter(plumbing.NewHash(tc.pack)))
			idx, err := w.Index()
			require.NoError(t, err)

			var buf bytes.Buffer
			require.NoError(t, Encode(&buf, hash.New(tc.algorithm), idx))
			require.Equal(t, tc.headerAndEntries+tc.pack+tc.checksum, hex.EncodeToString(buf.Bytes()))

			if len(idx.Offset64) != 0 {
				idx.Offset64 = idx.Offset64[:15]
				require.ErrorIs(t, Encode(io.Discard, hash.New(tc.algorithm), idx), idxfile.ErrMalformedIdxFile)
			}
		})
	}
}

func TestEncodeMultipleChunks(t *testing.T) {
	t.Parallel()

	const count = 1025
	var w idxfile.Writer
	for i := range count {
		w.Add(plumbing.NewHash(fmt.Sprintf("%040x", i+1)), uint64(12+count-i), 0)
	}
	require.NoError(t, w.OnFooter(plumbing.ZeroHash))
	idx, err := w.Index()
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, Encode(&buf, hash.New(crypto.SHA1), idx))
	positions := make(chan uint32, count)
	require.NoError(t, Decode(&buf, count, idx.PackfileChecksum, positions))
	require.Len(t, positions, count)
	for i := range count {
		require.Equal(t, uint32(count-1-i), <-positions)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		fixture *fixtures.Fixture
		hasher  crypto.Hash
	}{
		{
			name:    "sha256 packfile",
			fixture: fixtures.ByTag("packfile").ByObjectFormat("sha256").One(),
			hasher:  crypto.SHA256,
		},
		{
			name:    "basic packfile",
			fixture: fixtures.Basic().One(),
			hasher:  crypto.SHA1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			idxf, err := tc.fixture.Idx()
			require.NoError(t, err)
			require.NotNil(t, idxf)

			idx := idxfile.NewMemoryIndex(tc.hasher.Size())
			idec := idxfile.NewDecoder(idxf, hash.New(tc.hasher))
			err = idec.Decode(idx)
			require.NoError(t, err)

			var buf bytes.Buffer
			h := hash.New(tc.hasher)

			err = Encode(&buf, h, idx)
			require.NoError(t, err)

			// Form expected entries based on the index so that they can
			// be cross-related to the generated rev file.
			count, err := idx.Count()
			require.NoError(t, err)

			offsetToPos := make(map[uint64]uint32)
			idxEntries, err := idx.Entries()
			require.NoError(t, err)

			var pos uint32
			for {
				entry, err := idxEntries.Next()
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				offsetToPos[entry.Offset] = pos
				pos++
			}
			idxEntries.Close()

			entriesByOffset, err := idx.EntriesByOffset()
			require.NoError(t, err)

			var want []uint32
			for {
				entry, err := entriesByOffset.Next()
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				want = append(want, offsetToPos[entry.Offset])
			}
			entriesByOffset.Close()

			// Decode the generated rev file so that the entries can be checked.
			idxPos := make(chan uint32)
			got := []uint32{}

			errCh := make(chan error, 1)
			go func() {
				errCh <- Decode(&buf, count, idx.PackfileChecksum, idxPos)
			}()

			for p := range idxPos {
				got = append(got, p)
			}

			require.NoError(t, <-errCh)
			assert.Equal(t, want, got)
		})
	}
}
