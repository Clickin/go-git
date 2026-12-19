package packfile

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"

	"github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// The first pass consumes exactly one pack (SSH need not send EOF).
// Subsequent seeks for delta resolution read only the captured bytes.
type incomingPack struct {
	io.Reader
	file *os.File
}

func (s *incomingPack) Seek(off int64, whence int) (int64, error) {
	if off != 0 || whence != io.SeekStart {
		s.Reader = s.file
	}
	return s.file.Seek(off, whence)
}

// IndexIncoming verifies and completes a possibly thin pack in an empty file.
// Scratch stores resolved deltas and must also read existing repository bases.
// Full objects are streamed, not retained or recompressed.
func IndexIncoming(r io.Reader, f *os.File, scratch storer.EncodedObjectStorer, format config.ObjectFormat) (plumbing.Hash, *idxfile.MemoryIndex, error) {
	var index idxfile.Writer
	src := &incomingPack{io.TeeReader(r, f), f}
	p := NewParser(src, WithStorage(scratch), WithObjectFormat(format), WithScannerObservers(&index))
	p.scanner.storage = nil
	p.lowMemoryMode = true
	p.scanner.lowMemoryMode = true
	sum, err := p.Parse()
	if err != nil {
		return sum, nil, err
	}
	if err = f.Truncate(p.Size()); err != nil {
		return sum, nil, err
	}
	var bases []plumbing.Hash
	for h, o := range p.cache.oiByHash {
		if o.externalRef {
			bases = append(bases, h)
		}
	}
	if len(bases) > 0 {
		sum, err = appendBases(f, p.Size()-int64(sum.Size()), scratch, format, bases, &index)
		if err != nil {
			return sum, nil, err
		}
	}
	idx, err := index.Index()
	if err != nil {
		return sum, nil, err
	}
	n, err := idx.Count()
	if err != nil {
		return sum, nil, err
	}
	if n != int64(len(p.cache.oi)+len(bases)) {
		return sum, nil, errors.New("duplicate pack object")
	}
	return sum, idx, nil
}

func appendBases(f *os.File, end int64, s storer.EncodedObjectStorer, format config.ObjectFormat, bases []plumbing.Hash, index *idxfile.Writer) (plumbing.Hash, error) {
	var count [4]byte
	if _, err := f.ReadAt(count[:], 8); err != nil {
		return plumbing.ZeroHash, err
	}
	binary.BigEndian.PutUint32(count[:], binary.BigEndian.Uint32(count[:])+uint32(len(bases)))
	if _, err := f.WriteAt(count[:], 8); err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := f.Seek(end, io.SeekStart); err != nil {
		return plumbing.ZeroHash, err
	}
	h, err := hash.FromObjectFormat(format)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err = io.CopyN(h, io.NewSectionReader(f, 0, end), end); err != nil {
		return plumbing.ZeroHash, err
	}
	crc := crc32.NewIEEE()
	enc := &Encoder{zw: sync.GetZlibWriter(io.Discard)}
	defer sync.PutZlibWriter(enc.zw)
	enc.hasher = h
	enc.w = newOffsetWriter(io.MultiWriter(f, crc, h))
	enc.w.offset = end
	for _, id := range bases {
		o, err := s.EncodedObject(plumbing.AnyObject, id)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		off := enc.w.Offset()
		crc.Reset()
		if err = enc.entry(newObjectToPack(o)); err != nil {
			return plumbing.ZeroHash, err
		}
		index.Add(id, uint64(off), crc.Sum32())
	}
	sum, err := enc.footer()
	if err != nil {
		return sum, err
	}
	return sum, index.OnFooter(sum)
}
