package keys

import (
	"bytes"
	"strings"
	"testing"
)

func TestGenerate_RoundTrip(t *testing.T) {
	p, err := Generate("ferry:test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Public, "ssh-ed25519 ") || !strings.HasSuffix(p.Public, " ferry:test") {
		t.Errorf("public line has unexpected shape (len %d)", len(p.Public))
	}
	if !bytes.Contains(p.Private, []byte("OPENSSH PRIVATE KEY")) {
		t.Error("private key is not in OpenSSH PEM format")
	}
	s, err := Signer(p.Private)
	if err != nil {
		t.Fatal(err)
	}
	if !SameKey(FormatPublic(s.PublicKey()), p.Public) {
		t.Error("signer public key does not match generated public key")
	}
	fp := Fingerprint(p.Public)
	if !strings.HasPrefix(fp, "SHA256:") {
		t.Errorf("fingerprint = %q", fp)
	}
	if Fingerprint(FormatPublic(s.PublicKey())) != fp {
		t.Error("fingerprint must ignore the comment")
	}
}

func TestGenerate_Unique(t *testing.T) {
	a, _ := Generate("")
	b, _ := Generate("")
	if a.Public == b.Public {
		t.Error("two generated keys are identical")
	}
}

func TestSigner_ErrorHidesKeyMaterial(t *testing.T) {
	junk := []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nsecretsecret\n-----END OPENSSH PRIVATE KEY-----\n")
	_, err := Signer(junk)
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "secretsecret") {
		t.Error("error message leaks key material")
	}
	if _, err := Signer(nil); err == nil {
		t.Error("want error for empty key")
	}
}

func TestFingerprint_Invalid(t *testing.T) {
	if Fingerprint("") != "" || Fingerprint("garbage") != "" {
		t.Error("invalid input should give empty fingerprint")
	}
	if SameKey("garbage", "garbage") {
		t.Error("unparseable keys are never the same key")
	}
}
