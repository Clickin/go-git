package packfile

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"slices"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	packutil "github.com/go-git/go-git/v6/plumbing/format/packfile/util"
	gitbinary "github.com/go-git/go-git/v6/utils/binary"
)

type reuseSource interface {
	ForEachPackForReuse(func(io.ReadSeeker, *idxfile.MemoryIndex) error) error
}

// ThinBases describes objects the receiver has and optional same-path
// candidates for new deltas. A candidate must also be in Common.
type ThinBases struct {
	Common    map[plumbing.Hash]plumbing.ObjectType
	Preferred map[plumbing.Hash]plumbing.Hash
}

// Unseen output entries have offset zero. Negative values denote
// entries scheduled but not yet emitted. Real offsets start at 12.
const (
	queued   = -1
	visiting = -2
)

type reuseEncoder struct {
	*Encoder
	ctx     context.Context
	offsets map[plumbing.Hash]int64
	bases   *ThinBases
	buf     []byte
	window  uint
	batch   []*ObjectToPack
	bytes   int64
}

// EncodeWithReuse writes exactly hashes. The caller may supply known common
// objects for a thin pack; nil means a self-contained pack. A zero window
// disables deltas, including reuse, just as in Encode.
func (e *Encoder) EncodeWithReuse(ctx context.Context, hashes []plumbing.Hash, window uint, bases *ThinBases) (plumbing.Hash, error) {
	if err := ctx.Err(); err != nil {
		return plumbing.ZeroHash, err
	}
	if e.objectSelector != e.deltaSelector {
		return e.Encode(hashes, window)
	}
	defer e.releaseWriter()
	r := &reuseEncoder{Encoder: e, ctx: ctx, offsets: make(map[plumbing.Hash]int64, len(hashes)), bases: bases, window: min(window, 32)}
	for _, h := range hashes {
		r.offsets[h] = 0
	}
	if err := e.head(len(r.offsets)); err != nil {
		return plumbing.ZeroHash, err
	}
	if src, ok := e.deltaSelector.storer.(reuseSource); ok {
		if err := src.ForEachPackForReuse(r.pack); err != nil {
			return plumbing.ZeroHash, err
		}
	}
	for _, h := range hashes {
		if r.offsets[h] == 0 {
			if err := r.fallback(h); err != nil {
				return plumbing.ZeroHash, err
			}
		}
	}
	if err := r.flush(); err != nil {
		return plumbing.ZeroHash, err
	}
	return e.footer()
}

// OIDs come only from the verified index. Match the pack identity and
// count before using adjacent offsets as compressed entry boundaries.
func (r *reuseEncoder) pack(f io.ReadSeeker, idx *idxfile.MemoryIndex) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	// Small fetches often touch only loose objects. Don't build a reverse
	// index for a whole pack when no remaining object can use it.
	if len(r.offsets) < 1024 {
		found := false
		for h, offset := range r.offsets {
			if offset != 0 {
				continue
			}
			if ok, _ := idx.Contains(h); ok {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	id := idx.PackfileChecksum
	end, err := f.Seek(-int64(id.Size()), io.SeekEnd)
	if err != nil || end < 12 {
		return nil
	}
	var trailer [32]byte
	if _, err = io.ReadFull(f, trailer[:id.Size()]); err != nil || !bytes.Equal(trailer[:id.Size()], id.Bytes()) {
		return nil
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	var hdr [12]byte
	n, err := idx.Count()
	if err != nil || n == 0 {
		return nil
	}
	if _, err = io.ReadFull(f, hdr[:]); err != nil || string(hdr[:4]) != "PACK" || binary.BigEndian.Uint32(hdr[4:]) != VersionSupported || int64(binary.BigEndian.Uint32(hdr[8:])) != n {
		return nil
	}
	entries, err := idx.PackOrder()
	if err != nil || int64(len(entries)) != n || entries[0].Offset != 12 || entries[n-1].Offset >= uint64(end) {
		return nil
	}
	for i := 1; i < len(entries); i++ {
		if entries[i].Offset <= entries[i-1].Offset {
			return nil
		}
	}
	p := packedSource{reuseEncoder: r, f: f, rd: bufio.NewReaderSize(f, 128<<10), pos: 12, idx: idx, entries: entries, end: uint64(end)}
	for i, row := range entries {
		if i%1024 == 0 && r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		if off, want := r.offsets[row.Entry(idx).Hash]; want && off == 0 {
			if err := p.emit(i, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

type packedSource struct {
	*reuseEncoder
	f         io.ReadSeeker
	rd        *bufio.Reader
	pos       uint64
	idx       *idxfile.MemoryIndex
	entries   []idxfile.PackPosition
	end       uint64
	remaining int64
}

func (p *packedSource) find(off uint64) (int, bool) {
	return slices.BinarySearchFunc(p.entries, off, func(e idxfile.PackPosition, v uint64) int { return cmp.Compare(e.Offset, v) })
}

// Validate before writing anything: an index mismatch or a short read must
// leave the encoder free to fetch the object through the normal storer.
func (p *packedSource) read(i int) []byte {
	e := p.entries[i].Entry(p.idx)
	end := p.end
	if i+1 < len(p.entries) {
		end = p.entries[i+1].Offset
	}
	size := end - e.Offset
	if size < 3 {
		return nil
	}
	if p.pos != e.Offset {
		if _, err := p.f.Seek(int64(e.Offset), io.SeekStart); err != nil {
			return nil
		}
		p.rd.Reset(p.f)
	}
	// For large entries verify in a streaming pass and rewind. Keep
	// enough bytes to parse any object header and delta reference.
	p.remaining = 0
	if size > batchBytes {
		p.remaining = int64(size) - 64
		size = 64
	}
	p.buf = slices.Grow(p.buf[:0], int(size))[:size]
	if _, err := io.ReadFull(p.rd, p.buf); err != nil {
		p.pos = 0
		return nil
	}
	p.pos = e.Offset + size
	checksum := crc32.ChecksumIEEE(p.buf)
	if p.remaining != 0 {
		start := p.pos
		if err := p.tail(io.Discard, checksum, e.CRC32); err != nil {
			return nil
		}
		if _, err := p.f.Seek(int64(start), io.SeekStart); err != nil {
			return nil
		}
		p.rd.Reset(p.f)
		p.pos = start
	} else if checksum != e.CRC32 {
		return nil
	}
	return p.buf
}

// Reject replacement between the validation pass and the copy rather
// than appending a valid pack checksum to a truncated or changed object.
func (p *packedSource) tail(w io.Writer, sum, want uint32) error {
	for left := p.remaining; left > 0; {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		n := int(min(left, int64(p.rd.Size())))
		b, err := p.rd.Peek(n)
		if err != nil {
			p.pos = 0
			return err
		}
		sum = crc32.Update(sum, crc32.IEEETable, b)
		if _, err = w.Write(b); err != nil {
			return err
		}
		if _, err = p.rd.Discard(n); err != nil {
			return err
		}
		p.pos += uint64(n)
		left -= int64(n)
	}
	if sum != want {
		return errors.New("pack entry CRC mismatch")
	}
	return nil
}

func (p *packedSource) write(raw []byte, skip int, crc uint32) error {
	if _, err := p.w.Write(raw[skip:]); err != nil {
		return err
	}
	if p.remaining == 0 {
		return nil
	}
	return p.tail(p.w, crc32.ChecksumIEEE(raw), crc)
}

func (p *packedSource) emit(i, depth int) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	entry := p.entries[i].Entry(p.idx)
	h := entry.Hash
	raw := p.read(i)
	if raw == nil || depth > int(maxDepth) {
		return p.fallback(h)
	}
	typ := packutil.ObjectType(raw[0])
	if !typ.Valid() {
		return p.fallback(h)
	}
	rd := bytes.NewReader(raw[1:])
	size, err := packutil.VariableLengthSize(raw[0], rd)
	if err != nil || size > math.MaxInt64 || rd.Len() < 2 {
		return p.fallback(h)
	}
	if !typ.IsDelta() {
		p.offsets[h] = p.w.Offset()
		if p.index != nil {
			p.crc.Reset()
			defer p.indexEntry(h, p.w.Offset())
		}
		return p.write(raw, 0, entry.CRC32)
	}
	if p.window == 0 {
		return p.fallback(h)
	}
	var base plumbing.Hash
	if typ == plumbing.OFSDeltaObject {
		distance, err := gitbinary.ReadVariableWidthInt(rd)
		if err != nil || distance <= 0 || uint64(distance) >= entry.Offset {
			return p.fallback(h)
		}
		j, ok := p.find(entry.Offset - uint64(distance))
		if !ok {
			return p.fallback(h)
		}
		base = p.entries[j].Entry(p.idx).Hash
	} else {
		base.ResetBySize(h.Size())
		if _, err := base.ReadFrom(rd); err != nil {
			return p.fallback(h)
		}
	}
	if rd.Len() < 2 || base == h {
		return p.fallback(h)
	}
	off, inPack := p.offsets[base]
	if !inPack {
		if p.bases == nil || p.bases.Common[base] == plumbing.InvalidObject {
			return p.fallback(h)
		}
	} else if off <= 0 {
		// A REF_DELTA can point forward. Emit its base first, then reload
		// the target because recursive calls borrow the same scratch buffer.
		if off == 0 {
			pos, err := p.idx.FindOffset(base)
			j, ok := p.find(uint64(pos))
			if err != nil || !ok || p.entries[j].Entry(p.idx).Hash != base {
				return p.fallback(h)
			}
			p.offsets[h] = visiting
			if err := p.emit(j, depth+1); err != nil {
				return err
			}
			raw = p.read(i)
			if raw == nil {
				return p.fallback(h)
			}
		} else if off == visiting {
			return p.fallback(h)
		}
		if err := p.flush(); err != nil {
			return err
		}
		off = p.offsets[base]
		if off <= 0 {
			return p.fallback(h)
		}
	}
	p.offsets[h] = p.w.Offset()
	if p.index != nil {
		p.crc.Reset()
		defer p.indexEntry(h, p.w.Offset())
	}
	if err := p.deltaHeader(int64(size), base, off); err != nil {
		return err
	}
	return p.write(raw, len(raw)-rd.Len(), entry.CRC32)
}

// Bound original contents as well as the selector's window of delta
// indexes. Large objects are streamed individually, never held in a batch.
const batchBytes = 8 << 20

func (r *reuseEncoder) fallback(h plumbing.Hash) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	o, err := r.deltaSelector.encodedObject(h)
	if err != nil {
		return err
	}
	if r.window < 2 || len(r.offsets) > 250000 || !applyDelta[o.Type()] || o.Size() > batchBytes/2 || o.Size() < 32 {
		r.offsets[h] = r.w.Offset()
		return r.entry(newObjectToPack(o))
	}
	if len(r.batch) >= 2048 || r.bytes+o.Size() > batchBytes {
		if err := r.flush(); err != nil {
			return err
		}
	}
	r.batch = append(r.batch, newObjectToPack(o))
	r.bytes += o.Size()
	r.offsets[h] = queued
	return nil
}

func (r *reuseEncoder) tryThin(target *ObjectToPack, h plumbing.Hash) error {
	st := r.deltaSelector.storer
	size, err := st.EncodedObjectSize(h)
	if err != nil || size < 0 || size > batchBytes/2 || size > 16*target.Size() {
		return nil
	}
	obj, err := st.EncodedObject(target.Type(), h)
	if err != nil {
		return nil
	}
	base := newObjectToPack(obj)
	base.Offset = -1 // external; do not write the base itself
	window := deltaWindow{indexes: make(map[plumbing.Hash]*deltaIndex)}
	if err := r.deltaSelector.tryToDeltify(&window, base, target); err != nil {
		// A missing optional base mustn't prevent sending a loose object.
		target.BackToOriginal()
		return nil
	}
	base.SaveOriginalMetadata()
	base.CleanOriginal()
	base.Object = nil
	return nil
}

func (r *reuseEncoder) flush() error {
	if len(r.batch) == 0 {
		return nil
	}
	dw := r.deltaSelector
	dw.WindowMemory = batchBytes
	dw.sort(r.batch)
	if err := dw.walk(r.batch, r.window); err != nil {
		return err
	}
	for _, o := range r.batch {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.bases != nil && !o.IsDelta() {
			base := r.bases.Preferred[o.Hash()]
			if r.bases.Common[base] == o.Type() {
				if err := r.tryThin(o, base); err != nil {
					return err
				}
			}
		}
		if err := r.entry(o); err != nil {
			return err
		}
		r.offsets[o.Hash()] = o.Offset
	}
	clear(r.batch)
	r.batch = r.batch[:0]
	r.bytes = 0
	return nil
}
