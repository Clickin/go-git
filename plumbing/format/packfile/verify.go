package packfile

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"sort"

	"github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	packutil "github.com/go-git/go-git/v6/plumbing/format/packfile/util"
	"github.com/go-git/go-git/v6/plumbing/hash"
	gitbinary "github.com/go-git/go-git/v6/utils/binary"
)

type verifiedObject struct {
	kind plumbing.ObjectType
	data []byte
}

type verifier struct {
	ctx   context.Context
	f     *os.File
	idx   *idxfile.MemoryIndex
	rows  []idxfile.PackPosition
	end   int64
	cache map[int64]verifiedObject
	used  int
	rd    *bufio.Reader
}

// Verify checks a self-contained pack against a decoded, checksummed index.
// visit receives each object (data may be nil for blobs); large blobs stream directly
// into the hasher unless needed as delta bases.
func Verify(ctx context.Context, f *os.File, idx *idxfile.MemoryIndex, format config.ObjectFormat, visit func(plumbing.Hash, plumbing.ObjectType, []byte) error) error {
	h, err := hash.FromObjectFormat(format)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	end := st.Size() - int64(h.Size())
	rows, err := idx.PackOrder()
	if err != nil {
		return err
	}
	if end < 12 || len(rows) > 0 && rows[0].Offset != 12 || len(rows) == 0 && end != 12 {
		return ErrMalformedPackfile
	}
	in := bufio.NewReaderSize(io.NewSectionReader(f, 0, st.Size()), 128<<10)
	var hdr [12]byte
	if _, err = io.ReadFull(in, hdr[:]); err != nil {
		return err
	}
	if string(hdr[:4]) != "PACK" || binary.BigEndian.Uint32(hdr[4:]) != VersionSupported || int(binary.BigEndian.Uint32(hdr[8:])) != len(rows) {
		return ErrMalformedPackfile
	}
	h.Write(hdr[:])
	v := verifier{ctx: ctx, f: f, idx: idx, rows: rows, end: end, cache: make(map[int64]verifiedObject), rd: bufio.NewReader(nil)}
	crc := crc32.NewIEEE()
	out := io.MultiWriter(h, crc)
	buf := make([]byte, 32<<10)
	for i, row := range rows {
		if err = ctx.Err(); err != nil {
			return err
		}
		entry := row.Entry(idx)
		n := v.length(i)
		if n <= 0 || row.Offset >= uint64(end) {
			return ErrMalformedPackfile
		}
		crc.Reset()
		if _, err = io.CopyBuffer(out, io.LimitReader(in, n), buf); err != nil {
			return err
		}
		if crc.Sum32() != entry.CRC32 {
			return ErrMalformedPackfile
		}
	}
	trailer := make([]byte, h.Size())
	if _, err = io.ReadFull(in, trailer); err != nil {
		return err
	}
	if !bytes.Equal(h.Sum(nil), trailer) || !bytes.Equal(idx.PackfileChecksum.Bytes(), trailer) {
		return ErrMalformedPackfile
	}
	for i, row := range rows {
		entry := row.Entry(idx)
		off, err := idx.FindOffset(entry.Hash)
		if err != nil || off != int64(entry.Offset) {
			return ErrMalformedPackfile
		}
		o, err := v.object(i, 0)
		if err != nil {
			return err
		}
		if visit != nil {
			if err = visit(entry.Hash, o.kind, o.data); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *verifier) length(i int) int64 {
	end := v.end
	if i+1 < len(v.rows) {
		end = int64(v.rows[i+1].Offset)
	}
	return end - int64(v.rows[i].Offset)
}

func (v *verifier) object(i, depth int) (verifiedObject, error) {
	var o verifiedObject
	if err := v.ctx.Err(); err != nil {
		return o, err
	}
	if depth > maxDeltaChainDepth {
		return o, ErrMalformedPackfile
	}
	e := v.rows[i].Entry(v.idx)
	off := int64(e.Offset)
	if cached, ok := v.cache[off]; ok {
		return cached, nil
	}
	src := io.NewSectionReader(v.f, off, v.length(i))
	r := v.rd
	r.Reset(src)
	b, err := r.ReadByte()
	if err != nil {
		return o, err
	}
	o.kind = packutil.ObjectType(b)
	size, err := packutil.VariableLengthSize(b, r)
	if err != nil || !o.kind.Valid() || int64(size) < 0 {
		return o, ErrMalformedPackfile
	}
	var base int64
	switch o.kind {
	case plumbing.OFSDeltaObject:
		distance, err := gitbinary.ReadVariableWidthInt(r)
		if err != nil || distance <= 0 || distance >= off {
			return o, ErrMalformedPackfile
		}
		base = off - distance
	case plumbing.REFDeltaObject:
		var id plumbing.Hash
		id.ResetBySize(e.Hash.Size())
		if _, err = id.ReadFrom(r); err != nil {
			return o, err
		}
		base, err = v.idx.FindOffset(id)
		if err != nil {
			return o, err
		}
	}
	// Resolve the base before inflating this delta: a deep chain must not
	// retain the entire stack of uncompressed patches.
	var parent verifiedObject
	if o.kind.IsDelta() {
		j := sort.Search(len(v.rows), func(j int) bool { return int64(v.rows[j].Offset) >= base })
		if j == len(v.rows) || int64(v.rows[j].Offset) != base {
			return o, ErrMalformedPackfile
		}
		var ok bool
		if parent, ok = v.cache[base]; !ok {
			pos, _ := src.Seek(0, io.SeekCurrent)
			pos -= int64(r.Buffered())
			parent, err = v.object(j, depth+1)
			if err != nil {
				return o, err
			}
			if _, err = src.Seek(pos, io.SeekStart); err != nil {
				return o, err
			}
			r.Reset(src)
		}
	}
	format := e.Hash.Format()
	h := plumbing.NewHasher(format, o.kind, int64(size))
	var data bytes.Buffer
	stream := depth == 0 && o.kind == plumbing.BlobObject && size > 4<<20
	var dst io.Writer = &data
	if stream {
		dst = h
	} else {
		data.Grow(int(min(size, 64<<10)))
	}
	z, err := sync.GetZlibReader(r)
	if err != nil {
		return o, err
	}
	n, err := io.Copy(dst, io.LimitReader(z, int64(size)+1))
	sync.PutZlibReader(z)
	if err != nil {
		return o, err
	}
	if n != int64(size) {
		return o, ErrMalformedPackfile
	}
	if _, err = r.ReadByte(); err != io.EOF {
		return o, ErrMalformedPackfile
	}
	o.data = data.Bytes()
	if o.kind.IsDelta() {
		o.kind = parent.kind
		o.data, err = PatchDelta(parent.data, o.data)
		if err != nil {
			return o, err
		}
	}
	if !stream {
		h.Reset(o.kind, int64(len(o.data)))
		h.Write(o.data)
	}
	if h.Sum() != e.Hash {
		return o, ErrMalformedPackfile
	}
	const limit = 32 << 20
	if !stream && cap(o.data) < limit {
		if v.used+cap(o.data)+64 > limit {
			clear(v.cache)
			v.used = 0
		}
		v.cache[off] = o
		v.used += cap(o.data) + 64
	}
	return o, nil
}
