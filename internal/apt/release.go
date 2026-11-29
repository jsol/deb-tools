package apt

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FileSum is one index file listed in a Release file.
type FileSum struct {
	Size                      int64
	MD5, SHA1, SHA256, SHA512 string
}

func sumOf(data []byte) FileSum {
	md := md5.Sum(data)
	s1 := sha1.Sum(data)
	s256 := sha256.Sum256(data)
	s512 := sha512.Sum512(data)
	return FileSum{
		Size:   int64(len(data)),
		MD5:    hex.EncodeToString(md[:]),
		SHA1:   hex.EncodeToString(s1[:]),
		SHA256: hex.EncodeToString(s256[:]),
		SHA512: hex.EncodeToString(s512[:]),
	}
}

// Matches reports whether data has this size and SHA256 (or, if the Release
// file had no SHA256 for it, MD5).
func (f FileSum) Matches(data []byte) bool {
	got := sumOf(data)
	if got.Size != f.Size {
		return false
	}
	if f.SHA256 != "" {
		return got.SHA256 == f.SHA256
	}
	return f.MD5 != "" && got.MD5 == f.MD5
}

// Release is the parsed content of dists/<suite>/Release.
type Release struct {
	Fields Paragraph          // everything except the checksum lists
	Files  map[string]FileSum // path relative to the suite directory
}

var hashFields = []string{"MD5Sum", "SHA1", "SHA256", "SHA512"}

// ParseRelease parses a Release file.
func ParseRelease(data []byte) (*Release, error) {
	paras, err := ParseParagraphs(data)
	if err != nil {
		return nil, fmt.Errorf("Release: %w", err)
	}
	if len(paras) != 1 {
		return nil, fmt.Errorf("Release: expected 1 paragraph, got %d", len(paras))
	}
	r := &Release{Files: map[string]FileSum{}}
	for _, name := range paras[0].Names() {
		value := paras[0].Get(name)
		idx := slices.IndexFunc(hashFields, func(h string) bool { return strings.EqualFold(h, name) })
		if idx < 0 {
			r.Fields.Set(name, value)
			continue
		}
		for _, line := range strings.Split(value, "\n") {
			f := strings.Fields(line)
			if len(f) == 0 {
				continue
			}
			if len(f) != 3 {
				return nil, fmt.Errorf("Release: bad %s line %q", name, line)
			}
			size, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("Release: bad size in %q", line)
			}
			fs := r.Files[f[2]]
			if fs.Size != 0 && fs.Size != size {
				return nil, fmt.Errorf("Release: conflicting sizes for %s", f[2])
			}
			fs.Size = size
			switch idx {
			case 0:
				fs.MD5 = f[0]
			case 1:
				fs.SHA1 = f[0]
			case 2:
				fs.SHA256 = f[0]
			case 3:
				fs.SHA512 = f[0]
			}
			r.Files[f[2]] = fs
		}
	}
	return r, nil
}

// List returns the space-separated values of a field such as Architectures.
func (r *Release) List(name string) []string {
	return strings.Fields(r.Fields.Get(name))
}

// Bytes serializes the Release file with the given fields first (in the
// conventional order) and checksum lists sorted by path.
func (r *Release) Bytes() []byte {
	var p Paragraph
	for _, name := range r.Fields.Names() {
		p.Set(name, r.Fields.Get(name))
	}
	paths := make([]string, 0, len(r.Files))
	for k := range r.Files {
		paths = append(paths, k)
	}
	slices.Sort(paths)
	for i, h := range hashFields {
		var b strings.Builder
		for _, path := range paths {
			fs := r.Files[path]
			sum := [...]string{fs.MD5, fs.SHA1, fs.SHA256, fs.SHA512}[i]
			if sum == "" {
				continue
			}
			fmt.Fprintf(&b, "\n %s %16d %s", sum, fs.Size, path)
		}
		if b.Len() > 0 {
			p.Set(h, b.String())
		}
	}
	return p.Bytes()
}

// releaseDate formats a time the way apt-ftparchive does.
func releaseDate(t time.Time) string {
	return t.UTC().Format("Mon, 02 Jan 2006 15:04:05 UTC")
}
