package apt

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	"github.com/jsol/deb-tools/internal/store"
)

func testOptions(t *testing.T) (Options, openpgp.EntityList) {
	s, ring := testSigner(t)
	return Options{
		Suite: "stable", Component: "main", Origin: "test", Label: "Test", KeyFile: "archive-key.asc",
		Signer: s, Now: func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) },
		Sleep: func(time.Duration) {}, Logf: t.Logf,
	}, ring
}

func publish(t *testing.T, st store.Store, o Options, pkgs ...*Package) *Result {
	t.Helper()
	res, err := Publish(context.Background(), st, o, pkgs)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// checkRepo verifies the repository like apt does: InRelease signature,
// Release.gpg, every listed index against its checksums, and every package
// file against its Packages entry. It returns "name version arch" per index.
func checkRepo(t *testing.T, m *store.Mem, ring openpgp.EntityList) map[string][]string {
	t.Helper()
	obj := m.Objects()
	inRelease, ok := obj["dists/stable/InRelease"]
	if !ok {
		t.Fatal("no InRelease")
	}
	block, _ := clearsign.Decode(inRelease)
	if block == nil {
		t.Fatal("InRelease is not clearsigned")
	}
	if _, err := block.VerifySignature(ring, nil); err != nil {
		t.Fatalf("InRelease signature: %v", err)
	}
	release := obj["dists/stable/Release"]
	if !bytes.Equal(bytes.TrimRight(block.Plaintext, "\n"), bytes.TrimRight(release, "\n")) {
		t.Fatal("InRelease and Release differ")
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(ring, bytes.NewReader(release),
		bytes.NewReader(obj["dists/stable/Release.gpg"]), nil); err != nil {
		t.Fatalf("Release.gpg: %v", err)
	}
	rel, err := ParseRelease(release)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for path, sum := range rel.Files {
		data, ok := obj["dists/stable/"+path]
		if !ok {
			t.Fatalf("%s listed but missing", path)
		}
		if !sum.Matches(data) || sum.SHA512 == "" || sum.SHA1 == "" {
			t.Fatalf("%s does not match Release", path)
		}
		if !strings.HasSuffix(path, "/Packages") {
			continue
		}
		gz, err := gzip.NewReader(bytes.NewReader(obj["dists/stable/"+path+".gz"]))
		if err != nil {
			t.Fatal(err)
		}
		unz, _ := io.ReadAll(gz)
		if !bytes.Equal(unz, data) {
			t.Fatalf("%s.gz differs from %s", path, path)
		}
		stanzas, err := ParseParagraphs(data)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stanzas {
			deb, ok := obj[s.Get("Filename")]
			if !ok {
				t.Fatalf("%s: missing pool file", s.Get("Filename"))
			}
			if sumOf(deb).SHA256 != s.Get("SHA256") {
				t.Fatalf("%s: SHA256 mismatch", s.Get("Filename"))
			}
			out[path] = append(out[path], stanzaID(s))
		}
	}
	return out
}

func TestPublishNewRepository(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	p := makePackage(t, "rootsy-archive", "1.2.3", "amd64")
	res := publish(t, m, o, p)
	if len(res.Uploaded) != 1 || res.Uploaded[0] != "pool/main/r/rootsy-archive/rootsy-archive_1.2.3_amd64.deb" {
		t.Errorf("Uploaded = %v", res.Uploaded)
	}
	got := checkRepo(t, m, ring)
	if want := []string{"rootsy-archive 1.2.3 amd64"}; strings.Join(got["main/binary-amd64/Packages"], ",") != strings.Join(want, ",") {
		t.Errorf("index = %v", got)
	}
	rel, _ := ParseRelease(m.Objects()["dists/stable/Release"])
	for field, want := range map[string]string{
		"Origin": "test", "Label": "Test", "Suite": "stable", "Codename": "stable",
		"Architectures": "amd64", "Components": "main", "Date": "Sun, 29 Nov 2026 12:00:00 UTC",
	} {
		if got := rel.Fields.Get(field); got != want {
			t.Errorf("Release %s = %q, want %q", field, got, want)
		}
	}
	if !strings.Contains(string(m.Objects()["archive-key.asc"]), "PUBLIC KEY") {
		t.Error("public key not published")
	}
	if got := m.Meta("dists/stable/InRelease").CacheControl; got != "no-cache" {
		t.Errorf("InRelease Cache-Control = %q", got)
	}
	// The stanza keeps the control fields, including multi-line Description.
	idx, _ := ParseParagraphs(m.Objects()["dists/stable/main/binary-amd64/Packages"])
	if d := idx[0].Get("Description"); d != "test package\n More text.\n .\n Second paragraph." {
		t.Errorf("Description = %q", d)
	}
}

func TestPublishKeepsOtherPackages(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	publish(t, m, o, makePackage(t, "zeta", "1.0", "amd64"))
	publish(t, m, o, makePackage(t, "alpha", "2.0", "amd64"))
	publish(t, m, o, makePackage(t, "zeta", "1.1", "amd64"))
	got := checkRepo(t, m, ring)["main/binary-amd64/Packages"]
	want := "alpha 2.0 amd64,zeta 1.0 amd64,zeta 1.1 amd64"
	if strings.Join(got, ",") != want {
		t.Errorf("index = %v, want %s", got, want)
	}
}

func TestPublishArchitectures(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	publish(t, m, o, makePackage(t, "tool", "1.0", "amd64"))
	publish(t, m, o, makePackage(t, "docs", "1.0", "all"))
	publish(t, m, o, makePackage(t, "tool", "1.0", "arm64"))
	got := checkRepo(t, m, ring)
	if a := strings.Join(got["main/binary-amd64/Packages"], ","); a != "docs 1.0 all,tool 1.0 amd64" {
		t.Errorf("amd64 = %s", a)
	}
	// The new arm64 index also gets the existing arch:all package.
	if a := strings.Join(got["main/binary-arm64/Packages"], ","); a != "docs 1.0 all,tool 1.0 arm64" {
		t.Errorf("arm64 = %s", a)
	}
	rel, _ := ParseRelease(m.Objects()["dists/stable/Release"])
	if a := rel.Fields.Get("Architectures"); a != "amd64 arm64" {
		t.Errorf("Architectures = %s", a)
	}
}

func TestRepublishSameFileIsIdempotent(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	p := makePackage(t, "tool", "1.0", "amd64")
	publish(t, m, o, p)
	res := publish(t, m, o, p)
	if len(res.Uploaded) != 0 {
		t.Errorf("re-uploaded %v", res.Uploaded)
	}
	if got := checkRepo(t, m, ring)["main/binary-amd64/Packages"]; len(got) != 1 {
		t.Errorf("index = %v", got)
	}
}

func TestDifferentContentSameVersionIsRefused(t *testing.T) {
	m := store.NewMem()
	o, _ := testOptions(t)
	publish(t, m, o, makePackageWithPayload(t, "tool", "1.0", "amd64", "one"))
	before := m.Objects()
	_, err := Publish(context.Background(), m, o, []*Package{makePackageWithPayload(t, "tool", "1.0", "amd64", "two")})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if len(m.Objects()) != len(before) || !bytes.Equal(m.Objects()["dists/stable/Release"], before["dists/stable/Release"]) {
		t.Error("repository changed after a refused publish")
	}
}

func TestOtherComponentsAndSuitesUntouched(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	contrib := o
	contrib.Component = "contrib"
	publish(t, m, o, makePackage(t, "aa", "1", "amd64"))
	publish(t, m, contrib, makePackage(t, "bb", "1", "amd64"))
	publish(t, m, o, makePackage(t, "cc", "1", "amd64"))
	got := checkRepo(t, m, ring)
	if strings.Join(got["main/binary-amd64/Packages"], ",") != "aa 1 amd64,cc 1 amd64" ||
		strings.Join(got["contrib/binary-amd64/Packages"], ",") != "bb 1 amd64" {
		t.Errorf("indexes = %v", got)
	}
	rel, _ := ParseRelease(m.Objects()["dists/stable/Release"])
	if c := rel.Fields.Get("Components"); c != "contrib main" {
		t.Errorf("Components = %s", c)
	}
}

func TestConcurrentPublisherCausesRetry(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	publish(t, m, o, makePackage(t, "first", "1", "amd64"))

	// While our publish is between reading and re-checking Release, another
	// publisher adds "other". Our merge must be redone and keep both.
	other := makePackage(t, "other", "1", "amd64")
	releaseReads := 0
	m.GetHook = func(key string) error {
		if key != "dists/stable/Release" {
			return nil
		}
		releaseReads++
		if releaseReads == 2 { // the re-check of attempt 1
			m.GetHook = nil
			if _, err := Publish(context.Background(), m, o, []*Package{other}); err != nil {
				t.Errorf("concurrent publish: %v", err)
			}
		}
		return nil
	}
	res := publish(t, m, o, makePackage(t, "mine", "1", "amd64"))
	if res.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2", res.Attempts)
	}
	got := strings.Join(checkRepo(t, m, ring)["main/binary-amd64/Packages"], ",")
	if got != "first 1 amd64,mine 1 amd64,other 1 amd64" {
		t.Errorf("index = %s", got)
	}
}

func TestHalfWrittenIndexCausesRetry(t *testing.T) {
	m := store.NewMem()
	o, ring := testOptions(t)
	publish(t, m, o, makePackage(t, "first", "1", "amd64"))
	// Simulate another publisher that has uploaded a new index but not yet
	// its Release: the index no longer matches the Release we read.
	good := m.Objects()["dists/stable/main/binary-amd64/Packages"]
	m.Set("dists/stable/main/binary-amd64/Packages", append(append([]byte(nil), good...), "\nPackage: x\n"...))
	reads := 0
	m.GetHook = func(key string) error {
		if key == "dists/stable/main/binary-amd64/Packages" {
			reads++
			if reads == 2 { // the other publisher finished by our second attempt
				m.Set(key, good)
			}
		}
		return nil
	}
	res := publish(t, m, o, makePackage(t, "mine", "1", "amd64"))
	if res.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2", res.Attempts)
	}
	checkRepo(t, m, ring)
}

func TestUnreadableRepositoryIsNotTreatedAsEmpty(t *testing.T) {
	m := store.NewMem()
	o, _ := testOptions(t)
	publish(t, m, o, makePackage(t, "first", "1", "amd64"))
	before := m.Objects()["dists/stable/Release"]
	m.GetHook = func(key string) error {
		if strings.HasPrefix(key, "dists/") {
			return errors.New("access denied")
		}
		return nil
	}
	if _, err := Publish(context.Background(), m, o, []*Package{makePackage(t, "second", "1", "amd64")}); err == nil {
		t.Fatal("publish succeeded although Release was unreadable")
	}
	if !bytes.Equal(m.Objects()["dists/stable/Release"], before) {
		t.Error("Release was overwritten")
	}
}

func TestGivesUpWhenRepositoryKeepsChanging(t *testing.T) {
	m := store.NewMem()
	o, _ := testOptions(t)
	o.MaxAttempts = 3
	publish(t, m, o, makePackage(t, "first", "1", "amd64"))
	n := 0
	m.GetHook = func(key string) error {
		if key == "dists/stable/Release" {
			n++
			if n%2 == 0 { // every re-check sees a different Release
				m.Set(key, append(m.Objects()[key], '\n'))
			}
		}
		return nil
	}
	_, err := Publish(context.Background(), m, o, []*Package{makePackage(t, "mine", "1", "amd64")})
	if !errors.Is(err, errChanged) {
		t.Fatalf("err = %v", err)
	}
}

func TestDuplicateArgumentsRejected(t *testing.T) {
	o, _ := testOptions(t)
	p := makePackage(t, "tool", "1.0", "amd64")
	if _, err := Publish(context.Background(), store.NewMem(), o, []*Package{p, p}); err == nil {
		t.Fatal("accepted the same package twice")
	}
}
