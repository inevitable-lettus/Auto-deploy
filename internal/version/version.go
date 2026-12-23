// Package version matches release tags against a pattern and compares their versions as numbers.
package version

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
)

const placeholder = "{version}"

// Version is one to four numbers. Missing parts count as zero.
type Version struct {
	parts [4]uint64
	text  string
}

// Parse reads "1.4.0". It accepts one to four numbers separated by dots, and nothing else.
func Parse(s string) (Version, error) {
	v := Version{text: s}
	fields := strings.Split(s, ".")
	if len(fields) > len(v.parts) {
		return Version{}, fmt.Errorf("version %q has more than four parts", s)
	}
	for i, f := range fields {
		if f == "" || strings.Trim(f, "0123456789") != "" {
			return Version{}, fmt.Errorf("version %q is not numbers separated by dots", s)
		}
		n, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return Version{}, fmt.Errorf("version %q: %q is too large", s, f)
		}
		v.parts[i] = n
	}
	return v, nil
}

func (v Version) String() string { return v.text }

// Compare returns -1, 0 or 1. The parts are compared as numbers, so 1.10 is higher than 1.9.
func (v Version) Compare(o Version) int {
	for i := range v.parts {
		if c := cmp.Compare(v.parts[i], o.parts[i]); c != 0 {
			return c
		}
	}
	return 0
}

// Pattern is a tag pattern such as "v{version}-prod".
type Pattern struct{ prefix, suffix string }

// ParsePattern checks that the pattern contains {version} exactly once.
func ParsePattern(s string) (Pattern, error) {
	if strings.Count(s, placeholder) != 1 {
		return Pattern{}, fmt.Errorf("tag pattern %q must contain %s exactly once", s, placeholder)
	}
	prefix, suffix, _ := strings.Cut(s, placeholder)
	if strings.ContainsAny(prefix+suffix, "{} \t\n*?[\\^~:") {
		return Pattern{}, fmt.Errorf("tag pattern %q contains characters that a git tag cannot have", s)
	}
	return Pattern{prefix, suffix}, nil
}

// Match returns the version in the tag, or false when the tag is not a release for this pattern.
func (p Pattern) Match(tag string) (Version, bool) {
	rest, ok := strings.CutPrefix(tag, p.prefix)
	if !ok {
		return Version{}, false
	}
	rest, ok = strings.CutSuffix(rest, p.suffix)
	if !ok {
		return Version{}, false
	}
	v, err := Parse(rest)
	return v, err == nil
}
