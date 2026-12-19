package packfile

import (
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"os"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
)

// Keep the other checksums valid so each check has to stand on its own.
func TestVerifyChecksPackedObject(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := []byte("test")
	header := []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01")
	if _, err = f.Write(append(header, 0x34)); err != nil {
		t.Fatal(err)
	}
	zw := zlib.NewWriter(f)
	if _, err = zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	digest, err := hash.FromObjectFormat(config.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	digest.Write(body)
	sum, _ := plumbing.FromBytes(digest.Sum(nil))
	if _, err = sum.WriteTo(f); err != nil {
		t.Fatal(err)
	}
	h := plumbing.NewHasher(config.SHA1, plumbing.BlobObject, int64(len(data)))
	h.Write(data)
	for _, tc := range []string{"valid", "crc", "offset", "oid", "checksum"} {
		t.Run(tc, func(t *testing.T) {
			id, off, crc := h.Sum(), uint64(12), crc32.ChecksumIEEE(body[12:])
			switch tc {
			case "crc":
				crc++
			case "offset":
				off++
			case "oid":
				id = sum
			case "checksum":
				if _, err := f.WriteAt(binary.BigEndian.AppendUint32(nil, 0), int64(len(body))); err != nil {
					t.Fatal(err)
				}
			}
			var w idxfile.Writer
			w.Add(id, off, crc)
			if err := w.OnFooter(sum); err != nil {
				t.Fatal(err)
			}
			idx, err := w.Index()
			if err != nil {
				t.Fatal(err)
			}
			if err = Verify(t.Context(), f, idx, config.SHA1, nil); (err == nil) != (tc == "valid") {
				t.Fatal(err)
			}
		})
	}
}
