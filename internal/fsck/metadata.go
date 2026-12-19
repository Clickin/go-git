// Package fsck contains object checks shared by receive and offline fsck.
package fsck

import (
	"bufio"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// Metadata validates .gitmodules and .gitattributes. A syntax error in
// .gitmodules is only a warning during an offline check.
func Metadata(st storer.EncodedObjectStorer, id plumbing.Hash, modules, strict bool) error {
	o, err := st.EncodedObject(plumbing.BlobObject, id)
	if err != nil {
		return err
	}
	if !modules && o.Size() >= 100<<20 {
		return plumbing.ErrInvalidType
	}
	r, err := o.Reader()
	if err != nil {
		return err
	}
	defer r.Close()
	if !modules {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 2048), 2048)
		for scanner.Scan() {
		}
		return scanner.Err()
	}
	var cfg config.Config
	if err = config.NewDecoder(r).Decode(&cfg); err != nil {
		if !strict {
			return nil
		}
		return err
	}
	for _, sub := range cfg.Section("submodule").Subsections {
		if !pathutil.ValidStorageName(sub.Name) {
			return plumbing.ErrInvalidType
		}
		for _, option := range sub.Options {
			v := option.Value
			switch strings.ToLower(option.Key) {
			case "path", "url":
				if strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\r\n") {
					return plumbing.ErrInvalidType
				}
			case "update":
				if strings.HasPrefix(v, "!") {
					return plumbing.ErrInvalidType
				}
			}
		}
	}
	return nil
}

var validIdent = regexp.MustCompile(`^[^<>]* <[^<>]*> (0|[1-9][0-9]*) [+-][0-9]{4}$`)

// ValidSignature checks the identity and timestamp in a commit or tag.
func ValidSignature(line, key string) bool {
	value, ok := strings.CutPrefix(line, key)
	if !ok {
		return false
	}
	m := validIdent.FindStringSubmatch(value)
	if m == nil {
		return false
	}
	_, err := strconv.ParseInt(m[1], 10, 64)
	return err == nil
}
