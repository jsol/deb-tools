package apt

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jsol/deb-tools/internal/store"
)

// Options configures a repository and how to publish into it.
type Options struct {
	Suite     string // e.g. stable; also used as Codename
	Component string // e.g. main
	Origin    string
	Label     string
	KeyFile   string // public key path in the bucket, e.g. archive-key.asc
	Signer    *Signer

	MaxAttempts int                 // merge attempts when the repo changes underneath (default 5)
	Now         func() time.Time    // default time.Now
	Sleep       func(time.Duration) // default time.Sleep
	Logf        func(format string, args ...any)
}

// ErrConflict is returned when a package file already exists in the pool
// with different content: published versions are never replaced.
var ErrConflict = errors.New("already published with different content")

// errChanged means the repository changed while we were reading it.
var errChanged = errors.New("repository changed during publish")

// Result describes a successful publish.
type Result struct {
	Uploaded []string // pool paths uploaded (others already existed)
	Indexes  []string // index files rewritten
	Attempts int
}

const (
	cacheIndex = "no-cache"
	cachePool  = "public, max-age=31536000, immutable"
)

// Publish adds pkgs to the repository in st. The upload order keeps the
// repository consistent for clients at every point: package files, then
// Packages indexes, then Release.gpg, Release and InRelease. Store has no
// conditional writes, so before writing any index the remote Release is
// re-read and the merge redone if another publisher changed it meanwhile.
func Publish(ctx context.Context, st store.Store, o Options, pkgs []*Package) (*Result, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, errors.New("no packages to publish")
	}
	res := &Result{}

	seen := map[string]bool{}
	for _, p := range pkgs {
		id := p.Name + " " + p.Version + " " + p.Arch
		if seen[id] {
			return nil, fmt.Errorf("%s %s (%s) given twice", p.Name, p.Version, p.Arch)
		}
		seen[id] = true
		key := p.PoolPath(o.Component)
		existing, err := st.Get(ctx, key)
		switch {
		case err == nil:
			if !bytes.Equal(existing, p.Data) {
				return nil, fmt.Errorf("%s: %w; bump the version", key, ErrConflict)
			}
			o.Logf("%s already published", key)
		case errors.Is(err, store.ErrNotExist):
			if err := st.Put(ctx, key, p.Data, store.Meta{
				ContentType: "application/vnd.debian.binary-package", CacheControl: cachePool,
			}); err != nil {
				return nil, err
			}
			res.Uploaded = append(res.Uploaded, key)
			o.Logf("uploaded %s", key)
		default:
			return nil, err
		}
	}

	for attempt := 1; ; attempt++ {
		res.Attempts = attempt
		indexes, err := publishIndexes(ctx, st, o, pkgs)
		if err == nil {
			res.Indexes = indexes
			return res, nil
		}
		if !errors.Is(err, errChanged) {
			return nil, err
		}
		if attempt >= o.MaxAttempts {
			return nil, fmt.Errorf("%w; gave up after %d attempts", err, attempt)
		}
		o.Logf("%v, retrying (%d/%d)", err, attempt, o.MaxAttempts)
		o.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
}

func (o *Options) defaults() error {
	if o.Suite == "" || o.Component == "" {
		return errors.New("suite and component are required")
	}
	for _, s := range []string{o.Suite, o.Component} {
		if !archRe.MatchString(s) {
			return fmt.Errorf("invalid suite/component %q", s)
		}
	}
	if o.Signer == nil {
		return errors.New("a signer is required")
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 5
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = time.Sleep
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	return nil
}

// publishIndexes does one read-merge-write round. It returns errChanged if
// the repository was modified by someone else during the round.
func publishIndexes(ctx context.Context, st store.Store, o Options, pkgs []*Package) ([]string, error) {
	dist := path.Join("dists", o.Suite)
	base, err := st.Get(ctx, dist+"/Release")
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotExist) {
		return nil, err
	}
	rel := &Release{Files: map[string]FileSum{}}
	if exists {
		if rel, err = ParseRelease(base); err != nil {
			return nil, err
		}
	} else {
		o.Logf("no %s suite yet, creating it", o.Suite)
	}

	arches := map[string]bool{}
	for _, a := range rel.List("Architectures") {
		arches[a] = true
	}
	for _, p := range pkgs {
		if p.Arch != "all" {
			arches[p.Arch] = true
		}
	}
	if len(arches) == 0 {
		arches["amd64"] = true // an arch:all package needs at least one index
	}
	components := map[string]bool{o.Component: true}
	for _, c := range rel.List("Components") {
		components[c] = true
	}

	// Load the existing indexes of our component, verified against Release.
	current := map[string][]Paragraph{} // arch -> stanzas
	for a := range arches {
		key := indexPath(o.Component, a)
		stanzas, err := loadIndex(ctx, st, dist, key, rel)
		if err != nil {
			return nil, err
		}
		current[a] = stanzas
	}

	// Which indexes change: each package's own arch, every arch for "all".
	// A newly created arch index also gets the existing arch:all packages.
	var allStanzas []Paragraph
	for _, stanzas := range current {
		for _, s := range stanzas {
			if s.Get("Architecture") == "all" && !containsStanza(allStanzas, s) {
				allStanzas = append(allStanzas, s)
			}
		}
	}
	changed := map[string][]Paragraph{}
	for a := range arches {
		_, listed := rel.Files[indexPath(o.Component, a)]
		stanzas := current[a]
		if !listed && len(stanzas) == 0 {
			stanzas = append(stanzas, allStanzas...)
		}
		touched := !listed
		for _, p := range pkgs {
			if p.Arch != a && p.Arch != "all" {
				continue
			}
			stanzas = replaceStanza(stanzas, p.Stanza(o.Component))
			touched = true
		}
		if touched {
			changed[a] = stanzas
		}
	}

	// New Release: previous entries, with rewritten indexes replaced.
	out := &Release{Files: map[string]FileSum{}}
	for k, v := range rel.Files {
		out.Files[k] = v
	}
	type file struct {
		key  string
		data []byte
		meta store.Meta
	}
	var uploads []file
	var indexes []string
	for _, a := range sortedKeys(changed) {
		sortStanzas(changed[a])
		plain := JoinParagraphs(changed[a])
		gz, err := gzipBytes(plain)
		if err != nil {
			return nil, err
		}
		key := indexPath(o.Component, a)
		out.Files[key] = sumOf(plain)
		out.Files[key+".gz"] = sumOf(gz)
		uploads = append(uploads,
			file{dist + "/" + key, plain, store.Meta{ContentType: "text/plain; charset=utf-8", CacheControl: cacheIndex}},
			file{dist + "/" + key + ".gz", gz, store.Meta{ContentType: "application/gzip", CacheControl: cacheIndex}})
		indexes = append(indexes, dist+"/"+key)
	}

	out.Fields.Set("Origin", o.Origin)
	out.Fields.Set("Label", o.Label)
	out.Fields.Set("Suite", o.Suite)
	out.Fields.Set("Codename", o.Suite)
	out.Fields.Set("Date", releaseDate(o.Now()))
	out.Fields.Set("Architectures", strings.Join(sortedKeys(arches), " "))
	out.Fields.Set("Components", strings.Join(sortedKeys(components), " "))
	release := out.Bytes()
	inRelease, err := o.Signer.ClearSign(release)
	if err != nil {
		return nil, fmt.Errorf("signing InRelease: %w", err)
	}
	detached, err := o.Signer.DetachSign(release)
	if err != nil {
		return nil, fmt.Errorf("signing Release.gpg: %w", err)
	}

	// Last check before writing anything visible to clients.
	now, err := st.Get(ctx, dist+"/Release")
	switch {
	case err == nil:
		if !exists || !bytes.Equal(now, base) {
			return nil, errChanged
		}
	case errors.Is(err, store.ErrNotExist):
		if exists {
			return nil, errChanged
		}
	default:
		return nil, err
	}

	sig := store.Meta{ContentType: "application/pgp-signature", CacheControl: cacheIndex}
	text := store.Meta{ContentType: "text/plain; charset=utf-8", CacheControl: cacheIndex}
	uploads = append(uploads,
		file{dist + "/Release.gpg", detached, sig},
		file{dist + "/Release", release, text},
		file{dist + "/InRelease", inRelease, text})
	for _, f := range uploads {
		if err := st.Put(ctx, f.key, f.data, f.meta); err != nil {
			return nil, err
		}
	}
	if o.KeyFile != "" {
		pub, err := o.Signer.PublicKey()
		if err != nil {
			return nil, err
		}
		if err := st.Put(ctx, o.KeyFile, pub, store.Meta{ContentType: "application/pgp-keys", CacheControl: cacheIndex}); err != nil {
			return nil, err
		}
	}
	return indexes, nil
}

func indexPath(component, arch string) string {
	return path.Join(component, "binary-"+arch, "Packages")
}

// loadIndex reads one Packages index listed in rel and checks it against the
// Release checksums. An index that is listed but missing or different means
// another publish is in progress (errChanged); one that is not listed is new.
func loadIndex(ctx context.Context, st store.Store, dist, key string, rel *Release) ([]Paragraph, error) {
	sum, listed := rel.Files[key]
	if !listed {
		return nil, nil
	}
	data, err := st.Get(ctx, dist+"/"+key)
	if errors.Is(err, store.ErrNotExist) {
		return nil, fmt.Errorf("%s is listed in Release but missing: %w", key, errChanged)
	}
	if err != nil {
		return nil, err
	}
	if !sum.Matches(data) {
		return nil, fmt.Errorf("%s does not match Release: %w", key, errChanged)
	}
	stanzas, err := ParseParagraphs(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return stanzas, nil
}

func stanzaID(s Paragraph) string {
	return s.Get("Package") + " " + s.Get("Version") + " " + s.Get("Architecture")
}

func containsStanza(list []Paragraph, s Paragraph) bool {
	id := stanzaID(s)
	return slices.ContainsFunc(list, func(o Paragraph) bool { return stanzaID(o) == id })
}

// replaceStanza drops any stanza for the same package, version and
// architecture and adds s.
func replaceStanza(list []Paragraph, s Paragraph) []Paragraph {
	id := stanzaID(s)
	list = slices.DeleteFunc(slices.Clone(list), func(o Paragraph) bool { return stanzaID(o) == id })
	return append(list, s)
}

// sortStanzas orders by package name, keeping the existing order of versions.
func sortStanzas(list []Paragraph) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].Get("Package") < list[j].Get("Package") })
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func gzipBytes(data []byte) ([]byte, error) {
	var b bytes.Buffer
	zw, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
