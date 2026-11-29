package apt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/ulikunitz/xz"
)

// makeDeb builds a minimal .deb. compression is "gz", "xz" or "" (plain tar).
func makeDeb(t *testing.T, control string, compression string, payload string) []byte {
	t.Helper()
	tarball := func(files map[string]string) []byte {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for name, body := range files {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			tw.Write([]byte(body))
		}
		tw.Close()
		return b.Bytes()
	}
	compress := func(data []byte) []byte {
		var b bytes.Buffer
		switch compression {
		case "gz":
			zw := gzip.NewWriter(&b)
			zw.Write(data)
			zw.Close()
		case "xz":
			zw, err := xz.NewWriter(&b)
			if err != nil {
				t.Fatal(err)
			}
			zw.Write(data)
			zw.Close()
		default:
			return data
		}
		return b.Bytes()
	}
	suffix := ".tar"
	if compression != "" {
		suffix += "." + compression
	}
	var deb bytes.Buffer
	deb.WriteString("!<arch>\n")
	member := func(name string, body []byte) {
		fmt.Fprintf(&deb, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "100644", len(body))
		deb.Write(body)
		if len(body)%2 == 1 {
			deb.WriteByte('\n')
		}
	}
	member("debian-binary", []byte("2.0\n"))
	member("control"+suffix, compress(tarball(map[string]string{"./control": control})))
	member("data"+suffix, compress(tarball(map[string]string{"./usr/share/doc/payload": payload})))
	return deb.Bytes()
}

func makePackage(t *testing.T, name, version, arch string) *Package {
	t.Helper()
	return makePackageWithPayload(t, name, version, arch, "payload "+name+version)
}

func makePackageWithPayload(t *testing.T, name, version, arch, payload string) *Package {
	t.Helper()
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Test <t@example.invalid>\n"+
		"Description: test package\n More text.\n .\n Second paragraph.\n", name, version, arch)
	p, err := ParsePackage(makeDeb(t, control, "gz", payload))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// testKey returns a fresh signing key, armored, optionally passphrase-protected.
func testKey(t *testing.T, passphrase string) (armored string, ring openpgp.EntityList) {
	t.Helper()
	e, err := openpgp.NewEntity("Test Repo", "", "repo@example.invalid", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	ring = openpgp.EntityList{e}
	var pub bytes.Buffer
	e.Serialize(&pub)
	pubRing, err := openpgp.ReadKeyRing(&pub)
	if err != nil {
		t.Fatal(err)
	}
	if passphrase != "" {
		if err := e.EncryptPrivateKeys([]byte(passphrase), nil); err != nil {
			t.Fatal(err)
		}
	}
	var b strings.Builder
	w, _ := armor.Encode(&b, openpgp.PrivateKeyType, nil)
	if err := e.SerializePrivateWithoutSigning(w, nil); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return b.String(), pubRing
}

func testSigner(t *testing.T) (*Signer, openpgp.EntityList) {
	t.Helper()
	armored, ring := testKey(t, "")
	s, err := NewSigner(armored, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, ring
}
