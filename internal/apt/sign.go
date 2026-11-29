package apt

import (
	"bytes"
	"crypto"
	_ "crypto/sha512" // register SHA512 for signatures
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Signer signs Release files with an OpenPGP key.
type Signer struct {
	entity *openpgp.Entity
	config *packet.Config
}

// NewSigner reads an ASCII-armored private key, decrypting it with passphrase
// if it is protected.
func NewSigner(armored string, passphrase []byte) (*Signer, error) {
	ring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(armored))
	if err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}
	var e *openpgp.Entity
	for _, cand := range ring {
		if cand.PrivateKey != nil {
			e = cand
			break
		}
	}
	if e == nil {
		return nil, errors.New("signing key: no private key found")
	}
	if encrypted(e) {
		if len(passphrase) == 0 {
			return nil, errors.New("signing key is passphrase-protected; set APT_SIGNING_KEY_PASSPHRASE")
		}
		if err := e.DecryptPrivateKeys(passphrase); err != nil {
			return nil, fmt.Errorf("signing key: %w", err)
		}
	}
	s := &Signer{entity: e, config: &packet.Config{DefaultHash: crypto.SHA512}}
	if _, ok := e.SigningKey(s.config.Now()); !ok {
		return nil, errors.New("signing key: no valid signing (sub)key")
	}
	return s, nil
}

func encrypted(e *openpgp.Entity) bool {
	if e.PrivateKey != nil && e.PrivateKey.Encrypted {
		return true
	}
	for _, sk := range e.Subkeys {
		if sk.PrivateKey != nil && sk.PrivateKey.Encrypted {
			return true
		}
	}
	return false
}

// Fingerprint identifies the key in logs.
func (s *Signer) Fingerprint() string {
	return strings.ToUpper(fmt.Sprintf("%x", s.entity.PrimaryKey.Fingerprint))
}

// ClearSign produces InRelease.
func (s *Signer) ClearSign(msg []byte) ([]byte, error) {
	key, ok := s.entity.SigningKey(time.Now())
	if !ok {
		return nil, errors.New("no valid signing key")
	}
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, key.PrivateKey, s.config)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(msg); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// DetachSign produces Release.gpg.
func (s *Signer) DetachSign(msg []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&out, s.entity, bytes.NewReader(msg), s.config); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// PublicKey returns the ASCII-armored public key for clients.
func (s *Signer) PublicKey() ([]byte, error) {
	var out bytes.Buffer
	w, err := armor.Encode(&out, openpgp.PublicKeyType, nil)
	if err != nil {
		return nil, err
	}
	if err := s.entity.Serialize(w); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
