package apt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// Package is a .deb file to publish.
type Package struct {
	Name, Version, Arch string
	Control             Paragraph
	Data                []byte
	FileName            string // basename used in the pool
}

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)
	versionRe = regexp.MustCompile(`^([0-9]+:)?[0-9][A-Za-z0-9.+~-]*$`)
	archRe    = regexp.MustCompile(`^[a-z0-9-]+$`)
)

// ParsePackage reads the control file of a .deb and validates the fields
// that end up in repository paths.
func ParsePackage(data []byte) (*Package, error) {
	control, err := readControl(data)
	if err != nil {
		return nil, err
	}
	p := &Package{
		Name:    control.Get("Package"),
		Version: control.Get("Version"),
		Arch:    control.Get("Architecture"),
		Control: control,
		Data:    data,
	}
	if !nameRe.MatchString(p.Name) {
		return nil, fmt.Errorf("invalid Package %q", p.Name)
	}
	if !versionRe.MatchString(p.Version) {
		return nil, fmt.Errorf("invalid Version %q", p.Version)
	}
	if !archRe.MatchString(p.Arch) {
		return nil, fmt.Errorf("invalid Architecture %q", p.Arch)
	}
	// Debian pool file names drop the epoch.
	v := p.Version
	if i := strings.Index(v, ":"); i >= 0 {
		v = v[i+1:]
	}
	p.FileName = fmt.Sprintf("%s_%s_%s.deb", p.Name, v, p.Arch)
	return p, nil
}

// PoolPath is where the package lives in the repository.
func (p *Package) PoolPath(component string) string {
	prefix := p.Name[:1]
	if strings.HasPrefix(p.Name, "lib") && len(p.Name) > 3 {
		prefix = p.Name[:4]
	}
	return path.Join("pool", component, prefix, p.Name, p.FileName)
}

// Stanza is the package's entry in a Packages index.
func (p *Package) Stanza(component string) Paragraph {
	var s Paragraph
	for _, name := range p.Control.Names() {
		s.Set(name, p.Control.Get(name))
	}
	md := md5.Sum(p.Data)
	s1 := sha1.Sum(p.Data)
	s256 := sha256.Sum256(p.Data)
	s512 := sha512.Sum512(p.Data)
	s.Set("Filename", p.PoolPath(component))
	s.Set("Size", strconv.Itoa(len(p.Data)))
	s.Set("MD5sum", hex.EncodeToString(md[:]))
	s.Set("SHA1", hex.EncodeToString(s1[:]))
	s.Set("SHA256", hex.EncodeToString(s256[:]))
	s.Set("SHA512", hex.EncodeToString(s512[:]))
	return s
}

// readControl extracts and parses ./control from a .deb (an ar archive with
// debian-binary, control.tar[.gz|.xz|.zst] and data.tar.*).
func readControl(deb []byte) (Paragraph, error) {
	const magic = "!<arch>\n"
	if !bytes.HasPrefix(deb, []byte(magic)) {
		return Paragraph{}, errors.New("not a .deb file (no ar header)")
	}
	r := deb[len(magic):]
	for len(r) > 0 {
		if len(r) < 60 {
			return Paragraph{}, errors.New("truncated ar header")
		}
		hdr := r[:60]
		if string(hdr[58:60]) != "`\n" {
			return Paragraph{}, errors.New("corrupt ar header")
		}
		name := strings.TrimSuffix(strings.TrimSpace(string(hdr[0:16])), "/")
		size, err := strconv.ParseInt(strings.TrimSpace(string(hdr[48:58])), 10, 64)
		if err != nil || size < 0 || int64(len(r)-60) < size {
			return Paragraph{}, errors.New("corrupt ar member size")
		}
		body := r[60 : 60+size]
		if strings.HasPrefix(name, "control.tar") {
			return controlFromTar(name, body)
		}
		next := 60 + size
		if size%2 == 1 {
			next++ // members are 2-byte aligned
		}
		if int64(len(r)) < next {
			next = int64(len(r))
		}
		r = r[next:]
	}
	return Paragraph{}, errors.New("no control.tar member in .deb")
}

func controlFromTar(name string, body []byte) (Paragraph, error) {
	var rd io.Reader = bytes.NewReader(body)
	switch path.Ext(name) {
	case ".tar":
	case ".gz":
		zr, err := gzip.NewReader(rd)
		if err != nil {
			return Paragraph{}, err
		}
		rd = zr
	case ".xz":
		zr, err := xz.NewReader(rd)
		if err != nil {
			return Paragraph{}, err
		}
		rd = zr
	case ".zst":
		zr, err := zstd.NewReader(rd)
		if err != nil {
			return Paragraph{}, err
		}
		defer zr.Close()
		rd = zr
	default:
		return Paragraph{}, fmt.Errorf("unsupported %s", name)
	}
	tr := tar.NewReader(rd)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return Paragraph{}, errors.New("no control file in " + name)
		}
		if err != nil {
			return Paragraph{}, err
		}
		if path.Clean(h.Name) != "control" {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			return Paragraph{}, err
		}
		paras, err := ParseParagraphs(data)
		if err != nil {
			return Paragraph{}, fmt.Errorf("control: %w", err)
		}
		if len(paras) != 1 {
			return Paragraph{}, fmt.Errorf("control: expected 1 paragraph, got %d", len(paras))
		}
		return paras[0], nil
	}
}
