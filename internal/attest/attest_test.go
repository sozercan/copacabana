package attest

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	patchName   = "kind-registry:5000/patched/library/nginx"
	patchDigest = "sha256:9b1c"
)

var patch = Predicate{Source: Source{Name: "kind-registry:5000/library/nginx:1.25.3-alpine", Digest: "sha256:4f7a"}, Revision: 2}

// keyPair returns a public key, and an envelope signed with its private key.
func keyPair(t *testing.T) (ed25519.PublicKey, []byte) {
	t.Helper()
	dir := t.TempDir()
	if err := GenerateKey(dir); err != nil {
		t.Fatal(err)
	}
	private, privateErr := ReadPrivateKey(filepath.Join(dir, "signing.key"))
	public, publicErr := ReadPublicKey(filepath.Join(dir, "signing.pub"))
	if err := errors.Join(privateErr, publicErr); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPublicKey(filepath.Join(dir, "signing.key")); err == nil {
		t.Error("read a private key as a public one")
	}
	envelope, err := Sign(patchName, strings.TrimPrefix(patchDigest, "sha256:"), patch, private)
	if err != nil {
		t.Fatal(err)
	}
	return public, envelope
}

func TestVerify(t *testing.T) {
	pub, envelope := keyPair(t)
	otherPub, _ := keyPair(t)
	if got, err := Verify(envelope, pub, patchDigest); err != nil || got.Revision != 2 || got.Source != patch.Source {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	if _, err := Verify(envelope, otherPub, patchDigest); err == nil {
		t.Error("accepted a signature from an untrusted key")
	}
	if _, err := Verify(envelope, pub, "sha256:0000"); err == nil {
		t.Error("accepted a statement about another index")
	}
	if _, err := Verify(envelope, nil, patchDigest); err == nil {
		t.Error("accepted a signature without a trusted key")
	}
	var env Envelope
	if err := json.Unmarshal(envelope, &env); err != nil {
		t.Fatal(err)
	}
	env.Payload = []byte(strings.Replace(string(env.Payload), "sha256:4f7a", "sha256:evil", 1))
	tampered, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(tampered, pub, patchDigest); err == nil {
		t.Error("accepted a tampered payload")
	}
}

// A private key that can't be written leaves the public key alone, so the pair still matches.
func TestGenerateKeyKeepsPairTogether(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "signing.key"), 0o700); err != nil { // can't be written as a file
		t.Fatal(err)
	}
	public := filepath.Join(dir, "signing.pub")
	if err := os.WriteFile(public, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GenerateKey(dir); err == nil {
		t.Error("no error")
	}
	if got, err := os.ReadFile(public); err != nil || string(got) != "old" {
		t.Errorf("public key replaced: %q, %v", got, err)
	}
}
