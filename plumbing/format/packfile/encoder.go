package packfile

import (
	"crypto"
	"errors"
	"fmt"
	stdhash "hash"
	"hash/crc32"
	"io"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	cfgformat "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/utils/binary"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// ObjectSelector decides which objects go into a pack and in what
// order, including any delta relationships. The default selector is
// *DeltaSelector.
type ObjectSelector interface {
	ObjectsToPack(hashes []plumbing.Hash, packWindow uint) ([]*ObjectToPack, error)
}

// Encoder gets the data from the storage and write it into the writer in PACK
// format.
//
// The encoder has two selector fields: deltaSelector is the
// encoder's own *DeltaSelector, used internally for write-phase
// recovery (e.g. restoreOriginal on cyclic chains). objectSelector is
// what Encode calls to obtain the object list — by default the same
// *DeltaSelector, but a caller can override it via WithObjectSelector.
type Encoder struct {
	deltaSelector  *DeltaSelector
	objectSelector ObjectSelector
	w              *offsetWriter
	zw             sync.ZlibWriter
	hasher         hash.Hash

	useRefDeltas bool
	index        *idxfile.Writer
	crc          stdhash.Hash32
}

// WithIndex records output offsets and CRCs, including rewritten delta headers.
func WithIndex(index *idxfile.Writer) EncoderOption {
	return func(e *Encoder) {
		crc := crc32.NewIEEE()
		e.w.w = io.MultiWriter(e.w.w, crc)
		e.index, e.crc = index, crc
	}
}

func (e *Encoder) indexEntry(id plumbing.Hash, offset int64) {
	e.index.Add(id, uint64(offset), e.crc.Sum32())
}

// EncoderOption configures an Encoder at construction time.
type EncoderOption func(*Encoder)

// WithObjectSelector overrides the ObjectSelector used by Encode to
// produce the object list. The default is the encoder's own
// *DeltaSelector, which runs delta selection synchronously when
// Encode is called.
//
// Supplying a selector that returns a precomputed []*ObjectToPack
// (typically the result of a prior DeltaSelector.ObjectsToPack call)
// lets Encode skip the selection step and start writing pack bytes
// immediately. This is useful when the encoder's writer is something
// like an HTTP request body where a multi-second mid-stream stall
// trips server timeouts. The encoder still uses its own internal
// *DeltaSelector for recovery operations during the write phase
// (e.g. when a concurrent repack invalidates a chosen delta base),
// so the storer passed to NewEncoder must remain valid.
func WithObjectSelector(s ObjectSelector) EncoderOption {
	return func(e *Encoder) {
		if s != nil {
			e.objectSelector = s
		}
	}
}

// NewEncoder creates a new packfile encoder using a specific Writer and
// EncodedObjectStorer. By default deltas used to generate the packfile will be
// OFSDeltaObject. To use Reference deltas, set useRefDeltas to true.
//
// Optional EncoderOptions configure encoder behavior; see
// WithObjectSelector for the main use case (precomputed selection for
// streaming output).
func NewEncoder(w io.Writer, s storer.EncodedObjectStorer, useRefDeltas bool, opts ...EncoderOption) *Encoder {
	var of cfgformat.ObjectFormat
	if c, ok := s.(config.ConfigStorer); ok {
		cfg, err := c.Config()
		if err == nil {
			of = cfg.Extensions.ObjectFormat
		}
	}

	var h hash.Hash
	if of == cfgformat.SHA256 {
		h = hash.New(crypto.SHA256)
	} else {
		h = hash.New(crypto.SHA1)
	}

	mw := io.MultiWriter(w, h)
	ow := newOffsetWriter(mw)
	sel := NewDeltaSelector(s)
	e := &Encoder{
		deltaSelector:  sel,
		objectSelector: sel,
		w:              ow,
		hasher:         h,
		useRefDeltas:   useRefDeltas,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Encode creates a packfile containing all the objects referenced in
// hashes and writes it to the writer in the Encoder.  `packWindow`
// specifies the size of the sliding window used to compare objects
// for delta compression; 0 turns off delta compression entirely.
//
// The object set is produced by the configured ObjectSelector (see
// WithObjectSelector). The encoder's internal *DeltaSelector is still
// used for recovery operations during the write phase regardless of
// the configured selector.
func (e *Encoder) Encode(
	hashes []plumbing.Hash,
	packWindow uint,
) (plumbing.Hash, error) {
	defer e.releaseWriter()

	// Without delta selection no entry needs another object's contents.
	// Stream instead of retaining the entire inflated pack in memory.
	if packWindow == 0 && e.objectSelector == e.deltaSelector {
		if err := e.head(len(hashes)); err != nil {
			return plumbing.ZeroHash, err
		}
		for _, h := range hashes {
			o, err := e.deltaSelector.encodedObject(h)
			if err != nil {
				return plumbing.ZeroHash, err
			}
			if err := e.entry(newObjectToPack(o)); err != nil {
				return plumbing.ZeroHash, err
			}
		}
		return e.footer()
	}
	objects, err := e.objectSelector.ObjectsToPack(hashes, packWindow)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return e.encode(objects)
}

func (e *Encoder) encode(objects []*ObjectToPack) (plumbing.Hash, error) {
	if err := e.head(len(objects)); err != nil {
		return plumbing.ZeroHash, err
	}

	for _, o := range objects {
		if err := e.entry(o); err != nil {
			return plumbing.ZeroHash, err
		}
	}

	return e.footer()
}

func (e *Encoder) head(numEntries int) error {
	return binary.Write(
		e.w,
		signature,
		int32(VersionSupported),
		int32(numEntries),
	)
}

func (e *Encoder) entry(o *ObjectToPack) (err error) {
	if o.WantWrite() {
		// A cycle exists in this delta chain. This should only occur if a
		// selected object representation disappeared during writing
		// (for example due to a concurrent repack) and a different base
		// was chosen, forcing a cycle. Select something other than a
		// delta, and write this object.
		if err := e.deltaSelector.restoreOriginal(o); err != nil {
			return err
		}
		o.BackToOriginal()
	}

	if o.IsWritten() {
		return nil
	}

	o.MarkWantWrite()

	if err := e.writeBaseIfDelta(o); err != nil {
		return err
	}

	// We need to check if we already write that object due a cyclic delta chain
	if o.IsWritten() {
		return nil
	}

	o.Offset = e.w.Offset()
	if e.index != nil {
		e.crc.Reset()
		defer e.indexEntry(o.Hash(), o.Offset)
	}

	if o.IsDelta() {
		if err := e.writeDeltaHeader(o); err != nil {
			return err
		}
	} else {
		if err := e.entryHead(o.Type(), o.Size()); err != nil {
			return err
		}
	}

	if e.zw == nil {
		e.zw = sync.GetZlibWriter(e.w)
	} else {
		e.zw.Reset(e.w)
	}
	defer ioutil.CheckClose(e.zw, &err)

	or, err := o.Object.Reader()
	if err != nil {
		return err
	}

	defer ioutil.CheckClose(or, &err)

	_, err = ioutil.CopyBufferPool(e.zw, or)
	return err
}

func (e *Encoder) releaseWriter() {
	if e.zw != nil {
		// Do not retain the response stream in the pool.
		e.zw.Reset(io.Discard)
		sync.PutZlibWriter(e.zw)
		e.zw = nil
	}
}

func (e *Encoder) writeBaseIfDelta(o *ObjectToPack) error {
	if o.IsDelta() && o.Base.Offset >= 0 && !o.Base.IsWritten() {
		// We must write base first
		return e.entry(o.Base)
	}

	return nil
}

func (e *Encoder) writeDeltaHeader(o *ObjectToPack) error {
	return e.deltaHeader(o.Object.Size(), o.Base.Hash(), o.Base.Offset)
}

// External bases have no output offset and always require REF_DELTA.
func (e *Encoder) deltaHeader(size int64, base plumbing.Hash, offset int64) error {
	if e.useRefDeltas || offset <= 0 {
		if err := e.entryHead(plumbing.REFDeltaObject, size); err != nil {
			return err
		}
		_, err := base.WriteTo(e.w)
		return err
	}
	distance := e.w.Offset() - offset
	if distance <= 0 {
		return fmt.Errorf("bad offset for OFS_DELTA entry: %d", distance)
	}
	if err := e.entryHead(plumbing.OFSDeltaObject, size); err != nil {
		return err
	}
	return binary.WriteVariableWidthInt(e.w, distance)
}

func (e *Encoder) entryHead(typeNum plumbing.ObjectType, size int64) error {
	t := int64(typeNum)
	header := []byte{}
	c := (t << firstLengthBits) | (size & maskFirstLength)
	size >>= firstLengthBits
	for size != 0 {
		header = append(header, byte(c|maskContinue))
		c = size & int64(maskLength)
		size >>= lengthBits
	}

	header = append(header, byte(c))
	_, err := e.w.Write(header)

	return err
}

func (e *Encoder) footer() (plumbing.Hash, error) {
	h, ok := plumbing.FromBytes(e.hasher.Sum(nil))
	if !ok {
		return plumbing.ZeroHash, errors.New("packfile encoder yielded invalid hash")
	}

	_, err := h.WriteTo(e.w)
	if err == nil && e.index != nil {
		err = e.index.OnFooter(h)
	}
	return h, err
}

type offsetWriter struct {
	w      io.Writer
	offset int64
}

func newOffsetWriter(w io.Writer) *offsetWriter {
	return &offsetWriter{w: w}
}

func (ow *offsetWriter) Write(p []byte) (n int, err error) {
	n, err = ow.w.Write(p)
	ow.offset += int64(n)
	return n, err
}

func (ow *offsetWriter) Offset() int64 {
	return ow.offset
}
