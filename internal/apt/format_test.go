package apt

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
)

func TestParagraphRoundTrip(t *testing.T) {
	in := "Package: foo\nVersion: 1.0\nDescription: short\n long line\n .\n more\nConffiles:\n /etc/foo abc\n\n" +
		"# comment\nPackage: bar\nversion: 2\n"
	paras, err := ParseParagraphs([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(paras) != 2 {
		t.Fatalf("got %d paragraphs", len(paras))
	}
	if got := paras[0].Get("description"); got != "short\n long line\n .\n more" {
		t.Errorf("Description = %q", got)
	}
	if got := paras[1].Get("Version"); got != "2" {
		t.Errorf("case-insensitive Get = %q", got)
	}
	want := "Package: foo\nVersion: 1.0\nDescription: short\n long line\n .\n more\nConffiles:\n /etc/foo abc\n\n" +
		"Package: bar\nversion: 2\n"
	if got := string(JoinParagraphs(paras)); got != want {
		t.Errorf("serialized:\n%s\nwant:\n%s", got, want)
	}
}

func TestParagraphErrors(t *testing.T) {
	for _, in := range []string{" leading continuation\n", "no colon here\n", "A: 1\nA: 2\n", "Bad Name: x\n"} {
		if _, err := ParseParagraphs([]byte(in)); err == nil {
			t.Errorf("ParseParagraphs(%q) succeeded", in)
		}
	}
}

func TestParsePackage(t *testing.T) {
	control := "Package: libfoo1\nVersion: 2:1.2-3\nArchitecture: arm64\nDescription: x\n"
	for _, comp := range []string{"gz", "xz", ""} {
		p, err := ParsePackage(makeDeb(t, control, comp, "x"))
		if err != nil {
			t.Fatalf("%s: %v", comp, err)
		}
		if p.Name != "libfoo1" || p.Version != "2:1.2-3" || p.Arch != "arm64" {
			t.Errorf("%s: got %s %s %s", comp, p.Name, p.Version, p.Arch)
		}
		if got := p.PoolPath("main"); got != "pool/main/libf/libfoo1/libfoo1_1.2-3_arm64.deb" {
			t.Errorf("PoolPath = %s", got)
		}
	}
}

func TestParsePackageRejects(t *testing.T) {
	cases := map[string]string{
		"path in name": "Package: ../etc\nVersion: 1\nArchitecture: all\n",
		"bad version":  "Package: foo\nVersion: x/y\nArchitecture: all\n",
		"no arch":      "Package: foo\nVersion: 1\n",
	}
	for name, control := range cases {
		if _, err := ParsePackage(makeDeb(t, control, "gz", "x")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParsePackage([]byte("not a deb")); err == nil {
		t.Error("accepted garbage")
	}
}

func TestReleaseRoundTrip(t *testing.T) {
	r := &Release{Files: map[string]FileSum{}}
	r.Fields.Set("Origin", "o")
	r.Fields.Set("Architectures", "amd64 arm64")
	r.Files["main/binary-amd64/Packages"] = sumOf([]byte("abc"))
	r.Files["main/binary-amd64/Packages.gz"] = sumOf([]byte("abcd"))
	back, err := ParseRelease(r.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if got := back.List("Architectures"); len(got) != 2 || got[1] != "arm64" {
		t.Errorf("Architectures = %v", got)
	}
	if back.Files["main/binary-amd64/Packages"] != r.Files["main/binary-amd64/Packages"] {
		t.Errorf("Files = %+v", back.Files)
	}
	if !back.Files["main/binary-amd64/Packages"].Matches([]byte("abc")) || back.Files["main/binary-amd64/Packages"].Matches([]byte("abd")) {
		t.Error("Matches is wrong")
	}
}

func TestSigner(t *testing.T) {
	armored, ring := testKey(t, "secret")
	if _, err := NewSigner(armored, nil); err == nil {
		t.Fatal("accepted protected key without passphrase")
	}
	if _, err := NewSigner(armored, []byte("wrong")); err == nil {
		t.Fatal("accepted wrong passphrase")
	}
	s, err := NewSigner(armored, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("Origin: test\nSuite: stable\n")

	in, err := s.ClearSign(msg)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := clearsign.Decode(in)
	if block == nil || !bytes.Equal(block.Plaintext, msg) {
		t.Fatalf("clearsigned text differs: %q", in)
	}
	if _, err := block.VerifySignature(ring, nil); err != nil {
		t.Errorf("InRelease signature: %v", err)
	}

	sig, err := s.DetachSign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(ring, bytes.NewReader(msg), bytes.NewReader(sig), nil); err != nil {
		t.Errorf("Release.gpg signature: %v", err)
	}

	pub, err := s.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pub), "PRIVATE") {
		t.Fatal("public key export contains private material")
	}
	pubRing, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(pub))
	if err != nil || pubRing[0].PrivateKey != nil {
		t.Fatalf("exported key: %v", err)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(pubRing, bytes.NewReader(msg), bytes.NewReader(sig), nil); err != nil {
		t.Errorf("signature does not verify with exported key: %v", err)
	}
}
