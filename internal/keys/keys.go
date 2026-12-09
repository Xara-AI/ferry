// Package keys generates and handles the SSH key pairs ferry uses: one
// deploy key per project (read access to the git repo) and one key per
// server (login to the deploy target).
//
// ferry generates every key pair itself (ed25519). The private half is
// stored in ferry.db and only ever leaves this package as an ssh.Signer or
// as a short-lived 0600 file for git (see internal/gitrepo); the API only
// ever returns the public half.
package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Pair is a freshly generated key pair.
type Pair struct {
	Private []byte // OpenSSH private key PEM; store it, never return it
	Public  string // authorized_keys line, e.g. "ssh-ed25519 AAAA... ferry:xara"
}

// Generate creates a new ed25519 key pair. comment ends up at the end of
// the public key line so operators can tell keys apart in authorized_keys
// and in GitHub's deploy key list.
func Generate(comment string) (*Pair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("marshal public key: %w", err)
	}
	line := FormatPublic(sshPub)
	if comment != "" {
		line += " " + comment
	}
	return &Pair{Private: pem.EncodeToMemory(block), Public: line}, nil
}

// Signer parses a stored private key for use in SSH client auth.
func Signer(private []byte) (ssh.Signer, error) {
	if len(private) == 0 {
		return nil, errors.New("no private key stored")
	}
	s, err := ssh.ParsePrivateKey(private)
	if err != nil {
		// Never include the key material in the error.
		return nil, errors.New("stored private key is unreadable")
	}
	return s, nil
}

// FormatPublic renders a public key as "type base64" (authorized_keys
// format, no comment, no trailing newline). This is how host keys are
// stored.
func FormatPublic(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// ParsePublic parses an authorized_keys line.
func ParsePublic(line string) (ssh.PublicKey, error) {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	return k, nil
}

// Fingerprint returns the OpenSSH SHA256 fingerprint ("SHA256:...") of an
// authorized_keys line, or "" if it does not parse.
func Fingerprint(line string) string {
	if line == "" {
		return ""
	}
	k, err := ParsePublic(line)
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(k)
}

// SameKey reports whether two authorized_keys lines hold the same key,
// ignoring comments.
func SameKey(a, b string) bool {
	ka, err := ParsePublic(a)
	if err != nil {
		return false
	}
	kb, err := ParsePublic(b)
	if err != nil {
		return false
	}
	return FormatPublic(ka) == FormatPublic(kb)
}
