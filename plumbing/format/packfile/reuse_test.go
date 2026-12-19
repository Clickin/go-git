package packfile

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/storage/memory"
)

type reuseStore struct {
	*memory.Storage
	pack  []byte
	idx   *idxfile.MemoryIndex
	reads []plumbing.Hash
}

func (s *reuseStore) ForEachPackForReuse(fn func(io.ReadSeeker, *idxfile.MemoryIndex) error) error {
	return fn(bytes.NewReader(s.pack), s.idx)
}

func (s *reuseStore) EncodedObject(typ plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	s.reads = append(s.reads, h)
	return s.Storage.EncodedObject(typ, h)
}

func indexPack(t *testing.T, data []byte) *idxfile.MemoryIndex {
	t.Helper()
	w := new(idxfile.Writer)
	_, err := NewParser(NewScanner(bytes.NewReader(data)), WithScannerObservers(w)).Parse()
	require.NoError(t, err)
	idx, err := w.Index()
	require.NoError(t, err)
	return idx
}

func TestReuseEntries(t *testing.T) {
	for _, ref := range []bool{false, true} {
		st := &reuseStore{Storage: memory.NewStorage()}
		base := newObject(plumbing.BlobObject, bytes.Repeat([]byte("original"), 100))
		other := newObject(plumbing.BlobObject, []byte("not requested"))
		target := newObject(plumbing.BlobObject, append(bytes.Repeat([]byte("original"), 100), '!'))
		for _, o := range []plumbing.EncodedObject{base, other, target} {
			_, err := st.SetEncodedObject(o)
			require.NoError(t, err)
		}
		delta, err := GetDelta(base, target)
		require.NoError(t, err)
		encode := func(useRef, includeOther bool) []byte {
			var b bytes.Buffer
			root := newObjectToPack(base)
			objs := []*ObjectToPack{root}
			if includeOther {
				objs = append(objs, newObjectToPack(other))
			}
			objs = append(objs, newDeltaObjectToPack(root, target, delta))
			_, err := NewEncoder(&b, st, useRef).encode(objs)
			require.NoError(t, err)
			return b.Bytes()
		}
		st.pack = encode(ref, true)
		st.idx = indexPack(t, st.pack)
		both := []plumbing.Hash{target.Hash(), base.Hash()}
		send := func(ids []plumbing.Hash, thin *ThinBases) []byte {
			st.reads = nil
			var buf bytes.Buffer
			_, err := NewEncoder(&buf, st, !ref).EncodeWithReuse(t.Context(), ids, 10, thin)
			require.NoError(t, err)
			return buf.Bytes()
		}
		// Omitting the intervening object changes the OFS distance. Converting
		// in both directions must leave the compressed streams untouched.
		require.Equal(t, encode(!ref, false), send(both, nil))
		require.Empty(t, st.reads)
		thin := &ThinBases{Common: map[plumbing.Hash]plumbing.ObjectType{base.Hash(): plumbing.BlobObject}}
		out := send(both[:1], thin)
		require.Empty(t, st.reads)
		require.Equal(t, byte(7), out[12]>>4&7)
		require.Contains(t, string(out), string(base.Hash().Bytes()))
		full := send(both[:1], nil)
		require.Equal(t, both[:1], st.reads)
		_, err = indexPack(t, full).FindOffset(target.Hash())
		require.NoError(t, err)
		// A bad CRC cannot result in even a partial copy of this entry.
		off, err := st.idx.FindOffset(target.Hash())
		require.NoError(t, err)
		st.pack[off+3] ^= 1
		recovered := send(both, nil)
		require.Equal(t, both[:1], st.reads)
		_, err = indexPack(t, recovered).FindOffset(target.Hash())
		require.NoError(t, err)
	}
}

func TestReuseLargeWholeObject(t *testing.T) {
	data := make([]byte, batchBytes+1024)
	_, err := rand.NewChaCha8([32]byte{}).Read(data)
	require.NoError(t, err)
	st := &reuseStore{Storage: memory.NewStorage()}
	h, err := st.SetEncodedObject(newObject(plumbing.BlobObject, data))
	require.NoError(t, err)
	var b bytes.Buffer
	_, err = NewEncoder(&b, st, false).Encode([]plumbing.Hash{h}, 0)
	require.NoError(t, err)
	st.pack = b.Bytes()
	require.Greater(t, len(st.pack), batchBytes)
	st.idx = indexPack(t, st.pack)
	st.reads = nil
	var out bytes.Buffer
	_, err = NewEncoder(&out, st, false).EncodeWithReuse(t.Context(), []plumbing.Hash{h}, 10, nil)
	require.NoError(t, err)
	require.Empty(t, st.reads)
	require.True(t, bytes.Equal(st.pack, out.Bytes()))
}

func TestReuseLooseWindow(t *testing.T) {
	st := memory.NewStorage()
	var ids []plumbing.Hash
	for i := range 3 {
		o := newObject(plumbing.BlobObject, append(bytes.Repeat([]byte("common"), 512), byte(i)))
		h, err := st.SetEncodedObject(o)
		require.NoError(t, err)
		ids = append(ids, h)
	}
	for _, window := range []uint{0, 10} {
		var b bytes.Buffer
		_, err := NewEncoder(&b, st, false).EncodeWithReuse(t.Context(), ids, window, nil)
		require.NoError(t, err)
		idx := indexPack(t, b.Bytes())
		deltas := 0
		for _, h := range ids {
			off, err := idx.FindOffset(h)
			require.NoError(t, err)
			if b.Bytes()[off]>>4&7 == byte(plumbing.OFSDeltaObject) {
				deltas++
			}
		}
		require.Equal(t, window > 0, deltas > 0)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := NewEncoder(io.Discard, st, false).EncodeWithReuse(ctx, ids, 10, nil)
	require.ErrorIs(t, err, context.Canceled)
}
