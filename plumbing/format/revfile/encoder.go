package revfile

import (
	"cmp"
	"crypto"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"reflect"
	"slices"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
)

// encoder is the internal state for encoding a rev file.
// It is not exported to prevent reuse - each Encode call creates fresh state.
type encoder struct {
	writer io.Writer
	hash   hash.Hash

	buf          []byte
	entries      []offsetEntry
	packChecksum plumbing.Hash
}

type offsetEntry struct {
	offset uint64
	pos    uint32
}

// stateFnEncode defines each individual state within the state machine that
// represents encoding a revfile.
type stateFnEncode func(*encoder) (stateFnEncode, error)

// Encode encodes a reverse index from a MemoryIndex to the writer.
// The reverse index maps pack offsets (sorted order) to index positions.
// This function is safe to call concurrently with different parameters.
func Encode(w io.Writer, h hash.Hash, idx *idxfile.MemoryIndex) error {
	if w == nil {
		return fmt.Errorf("nil writer")
	}
	v := reflect.ValueOf(w)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return fmt.Errorf("nil writer")
		}
	}

	if idx == nil {
		return fmt.Errorf("nil index")
	}

	h.Reset()
	e := &encoder{
		writer: w,
		hash:   h,
	}

	if err := e.buildReverseIndex(idx); err != nil {
		return err
	}

	for state := writeHeader; state != nil; {
		var err error
		state, err = state(e)
		if err != nil {
			return err
		}
	}
	return nil
}

// buildReverseIndex creates the reverse index mapping from the MemoryIndex.
// It maps from pack offset order to index position (sorted by hash).
func (e *encoder) buildReverseIndex(idx *idxfile.MemoryIndex) error {
	count, err := idx.Count()
	if err != nil {
		return err
	}

	e.entries = make([]offsetEntry, count)
	var pos uint32
	for fan, end := range idx.Fanout {
		if end == pos {
			continue
		}
		bucket := idx.FanoutMapping[fan]
		if end < pos || int64(end) > count || bucket < 0 || bucket >= len(idx.Offset32) {
			return idxfile.ErrMalformedIdxFile
		}
		offsets := idx.Offset32[bucket]
		if uint64(len(offsets)) < 4*uint64(end-pos) {
			return idxfile.ErrMalformedIdxFile
		}
		for ; pos < end; pos++ {
			offset := uint64(binary.BigEndian.Uint32(offsets))
			offsets = offsets[4:]
			// The high bit marks an index into the 64-bit offset table.
			const largeOffset = 1 << 31
			if offset&largeOffset != 0 {
				start := (offset &^ largeOffset) * 8
				if start+8 > uint64(len(idx.Offset64)) {
					return fmt.Errorf("%w: offset64 index out of range", idxfile.ErrMalformedIdxFile)
				}
				offset = binary.BigEndian.Uint64(idx.Offset64[start:])
			}
			e.entries[pos] = offsetEntry{offset: offset, pos: pos}
		}
	}
	slices.SortFunc(e.entries, func(a, b offsetEntry) int {
		return cmp.Compare(a.offset, b.offset)
	})

	e.buf = make([]byte, 4*max(1, min(len(e.entries), 1024)))
	e.packChecksum = idx.PackfileChecksum
	return nil
}

func writeHeader(e *encoder) (stateFnEncode, error) {
	_, err := e.writer.Write(revHeader)
	if err != nil {
		return nil, err
	}

	_, err = e.hash.Write(revHeader)
	if err != nil {
		return nil, fmt.Errorf("failed to hash header: %w", err)
	}

	return writeVersion, nil
}

func writeVersion(e *encoder) (stateFnEncode, error) {
	binary.BigEndian.PutUint32(e.buf, VersionSupported)
	_, err := io.MultiWriter(e.hash, e.writer).Write(e.buf[:4])
	if err != nil {
		return nil, fmt.Errorf("failed to hash version: %w", err)
	}

	return writeHashFunction, nil
}

func writeHashFunction(e *encoder) (stateFnEncode, error) {
	hf := sha1Hash
	if e.hash.Size() == crypto.SHA256.Size() {
		hf = sha256Hash
	}

	binary.BigEndian.PutUint32(e.buf, hf)
	_, err := e.writer.Write(e.buf[:4])
	if err != nil {
		return nil, err
	}

	_, err = e.hash.Write(e.buf[:4])
	if err != nil {
		return nil, fmt.Errorf("failed to hash function %d: %w", hf, err)
	}

	return writeEntries, nil
}

func writeEntries(e *encoder) (stateFnEncode, error) {
	for chunk := range slices.Chunk(e.entries, len(e.buf)/4) {
		buf := e.buf[:4*len(chunk)]
		for i, entry := range chunk {
			binary.BigEndian.PutUint32(buf[4*i:], entry.pos)
		}
		if _, err := e.writer.Write(buf); err != nil {
			return nil, err
		}

		_, err := e.hash.Write(buf)
		if err != nil {
			return nil, fmt.Errorf("failed to hash entry: %w", err)
		}
	}

	return writePackChecksum, nil
}

func writePackChecksum(e *encoder) (stateFnEncode, error) {
	_, err := e.writer.Write(e.packChecksum.Bytes())
	if err != nil {
		return nil, err
	}

	_, err = e.hash.Write(e.packChecksum.Bytes())
	if err != nil {
		return nil, fmt.Errorf("failed to hash pack checksum: %w", err)
	}

	return writeRevChecksum, nil
}

func writeRevChecksum(e *encoder) (stateFnEncode, error) {
	checksum := e.hash.Sum(nil)

	_, err := e.writer.Write(checksum)
	return nil, err
}
