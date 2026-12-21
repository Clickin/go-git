package transport

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v6/internal/revwalk"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/storage"
)

// filterPolicy is the part of the repository configuration that decides
// whether upload-pack accepts a filter, as upload_pack_config and
// parse_object_filter_config in git's upload-pack.c read it.
//
// https://github.com/git/git/blob/2b8f67cf026274450a444a363100d33b45040298/upload-pack.c#L1264-L1330
type filterPolicy struct {
	// allow is uploadpack.allowFilter: whether filter is advertised and
	// accepted at all. Off by default.
	allow bool
	// fallback is uploadpackfilter.allow, for a filter with no
	// uploadpackfilter.<filter>.allow of its own. On by default.
	fallback bool
	// allowed holds uploadpackfilter.<filter>.allow by filter name.
	allowed map[string]bool
	// treeMaxDepth is uploadpackfilter.tree.maxDepth.
	treeMaxDepth uint64
}

// loadFilterPolicy reads the filter policy from the configuration of st. A
// value git cannot parse is an error, as git dies on it.
func loadFilterPolicy(st storage.Storer) (filterPolicy, error) {
	p := filterPolicy{fallback: true, allowed: map[string]bool{}, treeMaxDepth: math.MaxUint64}
	if view, ok := st.(*uploadStorage); ok {
		p.allow = view.allowFilter
	}
	cfg, err := st.Config()
	if err != nil {
		return p, err
	}
	if cfg.Raw == nil {
		return p, nil
	}
	for _, sec := range cfg.Raw.Sections {
		switch {
		case sec.IsName("uploadpack"):
			for _, o := range sec.Options {
				if o.IsKey("allowFilter") {
					if p.allow, err = parseGitBool("uploadpack.allowfilter", o.Value); err != nil {
						return p, err
					}
				}
			}
		case sec.IsName("uploadpackfilter"):
			for _, o := range sec.Options {
				if o.IsKey("allow") {
					if p.fallback, err = parseGitBool("uploadpackfilter.allow", o.Value); err != nil {
						return p, err
					}
				}
			}
			for _, sub := range sec.Subsections {
				for _, o := range sub.Options {
					key := "uploadpackfilter." + sub.Name + "." + strings.ToLower(o.Key)
					switch {
					case o.IsKey("allow"):
						if p.allowed[sub.Name], err = parseGitBool(key, o.Value); err != nil {
							return p, err
						}
					case sub.Name == "tree" && o.IsKey("maxDepth"):
						// Setting a maximum depth also allows the tree filter.
						p.allowed[sub.Name] = true
						if p.treeMaxDepth, err = parseGitUlong(key, o.Value); err != nil {
							return p, err
						}
					}
				}
			}
		}
	}
	return p, nil
}

// parseGitBool parses a boolean configuration value as git_config_bool
// does. An option written without a value, which git takes for true,
// cannot be told from an empty one here and is false, refusing filters.
func parseGitBool(key, v string) (bool, error) {
	switch strings.ToLower(v) {
	case "true", "yes", "on":
		return true, nil
	case "false", "no", "off", "":
		return false, nil
	}
	if i, err := strconv.ParseInt(v, 10, 64); err == nil {
		return i != 0, nil
	}
	return false, fmt.Errorf("bad boolean config value '%s' for '%s'", v, key)
}

// parseGitUlong parses an unsigned configuration value with an optional
// k, m or g unit suffix, as git_config_ulong does.
func parseGitUlong(key, v string) (uint64, error) {
	n, ok := parseUlongWithUnit(v)
	if !ok {
		return 0, fmt.Errorf("bad numeric config value '%s' for '%s'", v, key)
	}
	return n, nil
}

// parseUlongWithUnit parses an unsigned number with an optional k, m or g
// unit suffix, as git_parse_ulong does.
func parseUlongWithUnit(v string) (uint64, bool) {
	var unit uint64 = 1
	if v != "" {
		switch v[len(v)-1] {
		case 'k', 'K':
			unit = 1 << 10
		case 'm', 'M':
			unit = 1 << 20
		case 'g', 'G':
			unit = 1 << 30
		}
		if unit != 1 {
			v = v[:len(v)-1]
		}
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n > math.MaxUint64/unit {
		return 0, false
	}
	return n * unit, true
}

// filterSpec is a parsed filter-spec, as git's
// gently_parse_list_objects_filter produces it.
//
// https://github.com/git/git/blob/2b8f67cf026274450a444a363100d33b45040298/list-objects-filter-options.c#L44-L118
type filterSpec struct {
	// name is the filter's name in uploadpackfilter.<filter>.allow.
	name string
	// depth is the depth of a tree filter.
	depth uint64
	// filter is what a filter other than tree, sparse:oid or combine omits.
	filter revwalk.Filter
	// subs are the filters a combine filter combines.
	subs []filterSpec
}

// reservedFilterChars are the characters other than whitespace and control
// characters that a combine filter's sub-filter must percent-encode.
const reservedFilterChars = "~`!@#$^&*()[]{}\\;'\",<>?"

// parseFilterSpec parses spec as git does on upload-pack's filter line.
func parseFilterSpec(spec string) (filterSpec, error) {
	switch {
	case spec == "auto":
		return filterSpec{}, errors.New("'auto' filter not supported by this command")
	case spec == "blob:none":
		return filterSpec{name: "blob:none", filter: revwalk.Filter{OmitBlobs: true}}, nil
	case strings.HasPrefix(spec, "blob:limit="):
		n, ok := parseUlongWithUnit(strings.TrimPrefix(spec, "blob:limit="))
		if !ok {
			break
		}
		if n == 0 {
			return filterSpec{name: "blob:limit", filter: revwalk.Filter{OmitBlobs: true}}, nil
		}
		// A limit past the largest blob size omits no blob.
		return filterSpec{name: "blob:limit", filter: revwalk.Filter{BlobLimit: int64(min(n, math.MaxInt64))}}, nil
	case strings.HasPrefix(spec, "tree:"):
		n, ok := parseUlongWithUnit(strings.TrimPrefix(spec, "tree:"))
		if !ok {
			return filterSpec{}, errors.New("expected 'tree:<depth>'")
		}
		return filterSpec{name: "tree", depth: n}, nil
	case strings.HasPrefix(spec, "sparse:oid="):
		return filterSpec{name: "sparse:oid"}, nil
	case strings.HasPrefix(spec, "sparse:path="):
		return filterSpec{}, errors.New("sparse:path filters support has been dropped")
	case strings.HasPrefix(spec, "object:type="):
		typ := strings.TrimPrefix(spec, "object:type=")
		f := revwalk.Filter{OmitCommits: true, OmitTrees: true, OmitBlobs: true}
		switch typ {
		case "commit":
			f.OmitCommits = false
		case "tree":
			f.OmitTrees = false
		case "blob":
			f.OmitBlobs = false
		case "tag":
		default:
			return filterSpec{}, fmt.Errorf("'%s' for 'object:type=<type>' is not a valid object type", typ)
		}
		return filterSpec{name: "object:type", filter: f}, nil
	case strings.HasPrefix(spec, "combine:"):
		return parseCombineFilter(strings.TrimPrefix(spec, "combine:"))
	}
	return filterSpec{}, fmt.Errorf("invalid filter-spec '%s'", spec)
}

// parseCombineFilter parses the sub-filters of a combine filter, as git's
// parse_combine_filter does: they are separated by '+', empty ones are
// skipped, and each is percent-decoded after checking it escapes reserved
// characters.
func parseCombineFilter(arg string) (filterSpec, error) {
	if arg == "" {
		return filterSpec{}, errors.New("expected something after combine:") //nolint:revive,staticcheck // git's message
	}
	spec := filterSpec{name: "combine"}
	for raw := range strings.SplitSeq(arg, "+") {
		if raw == "" {
			continue
		}
		for _, c := range raw {
			if c <= ' ' || strings.ContainsRune(reservedFilterChars, c) {
				return filterSpec{}, fmt.Errorf("must escape char in sub-filter-spec: '%c'", c)
			}
		}
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			return filterSpec{}, fmt.Errorf("invalid filter-spec '%s'", raw)
		}
		sub, err := parseFilterSpec(decoded)
		if err != nil {
			return filterSpec{}, err
		}
		spec.subs = append(spec.subs, sub)
	}
	return spec, nil
}

// Only send filter refusals to the client, never storage or configuration errors.
type filterRefusal string

func (e filterRefusal) Error() string { return string(e) }
func (e filterRefusal) Unwrap() error { return ErrFilterNotSupported }

func refuseFilter(w io.WriteCloser, err error) error {
	if refusal, ok := errors.AsType[filterRefusal](err); ok {
		_, _ = pktline.WriteError(w, refusal)
	}
	_ = w.Close()
	return err
}

// check refuses a filter that p does not allow, as git's
// die_if_using_banned_filter does: the filter itself first, then each
// sub-filter of a combine filter.
func (p filterPolicy) check(spec filterSpec) error {
	allowed, ok := p.allowed[spec.name]
	if !ok {
		allowed = p.fallback
	}
	if !allowed {
		return filterRefusal(fmt.Sprintf("filter '%s' not supported", spec.name))
	}
	if spec.name == "tree" && spec.depth > p.treeMaxDepth {
		return filterRefusal(fmt.Sprintf("tree filter allows max depth %d, but got %d", p.treeMaxDepth, spec.depth))
	}
	for _, sub := range spec.subs {
		if err := p.check(sub); err != nil {
			return err
		}
	}
	return nil
}

// revlistFilter returns what spec omits. A combine filter omits what any of
// its sub-filters omits. It refuses sparse:oid because the walk does not
// yet support path-based object filtering.
func (spec filterSpec) revlistFilter() (revwalk.Filter, error) {
	switch spec.name {
	case "tree":
		if spec.depth > 0 {
			return revwalk.Filter{TreeDepth: spec.depth}, nil
		}
		return revwalk.Filter{OmitTrees: true, OmitBlobs: true}, nil
	case "sparse:oid":
		return revwalk.Filter{}, filterRefusal("filter 'sparse:oid' not supported")
	case "combine":
		if len(spec.subs) == 0 {
			// Git includes root trees but skips their contents for combine:+.
			return revwalk.Filter{TreeDepth: 1}, nil
		}
		var f revwalk.Filter
		for _, sub := range spec.subs {
			sf, err := sub.revlistFilter()
			if err != nil {
				return revwalk.Filter{}, err
			}
			f.OmitCommits = f.OmitCommits || sf.OmitCommits
			f.OmitTrees = f.OmitTrees || sf.OmitTrees
			f.OmitBlobs = f.OmitBlobs || sf.OmitBlobs
			if sf.TreeDepth > 0 && (f.TreeDepth == 0 || sf.TreeDepth < f.TreeDepth) {
				f.TreeDepth = sf.TreeDepth
			}
			if sf.BlobLimit > 0 && (f.BlobLimit == 0 || sf.BlobLimit < f.BlobLimit) {
				f.BlobLimit = sf.BlobLimit
			}
		}
		return f, nil
	}
	return spec.filter, nil
}

// uploadFilter returns what the filter-spec a client sent omits, refusing
// it as git does when the repository configuration of st does not allow it.
// No filter-spec omits nothing and returns nil.
func uploadFilter(st storage.Storer, spec string) (*revwalk.Filter, error) {
	if spec == "" {
		return nil, nil
	}
	policy, err := loadFilterPolicy(st)
	if err != nil {
		return nil, err
	}
	if !policy.allow {
		// filter is not advertised, so refuse it as upload-pack does with
		// uploadpack.allowFilter unset.
		return nil, fmt.Errorf("%w: %q", ErrFilterNotSupported, spec)
	}
	parsed, err := parseFilterSpec(spec)
	if err != nil {
		return nil, err
	}
	if err := policy.check(parsed); err != nil {
		return nil, err
	}
	f, err := parsed.revlistFilter()
	if err != nil {
		return nil, err
	}
	return &f, nil
}
