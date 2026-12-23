// Package attest builds, signs and verifies the in-toto attestation the verify Job attaches to every promoted patch.
package attest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/sozercan/copacabana/api/v1alpha1"
)

// Types used in the statement and envelope.
const (
	StatementType = "https://in-toto.io/Statement/v1"
	PredicateType = "https://copa.sh/attestation/patch/v1"
	PayloadType   = "application/vnd.in-toto+json"
)

// Statement is an in-toto v1 statement with the patch predicate.
type Statement struct {
	Type          string    `json:"_type"`
	Subject       []Subject `json:"subject"`
	PredicateType string    `json:"predicateType"`
	Predicate     Predicate `json:"predicate"`
}

// Subject names the patched index.
type Subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// Predicate records how a patch was built and what verification observed.
type Predicate struct {
	Source       Source             `json:"source"`
	Revision     int                `json:"revision"`
	Tag          string             `json:"tag"`
	Platforms    []PlatformRecord   `json:"platforms"`
	Builder      Builder            `json:"builder"`
	Verification VerificationRecord `json:"verification"`
}

// Source is the image the patch was built from.
type Source struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

// PlatformRecord is one platform of the patch.
type PlatformRecord struct {
	v1alpha1.PlatformPatch
	ReportRef string `json:"reportRef"`
	VEXRef    string `json:"vexRef,omitempty"`
	// Fixed lists vulnerability/package pairs the build claimed fixed and the rescan confirmed gone.
	Fixed []string `json:"fixed"`
}

// Builder records the tools and build that produced the patch.
type Builder struct {
	PatchBuild string `json:"patchBuild"`
	Worker     string `json:"worker"`
}

// VerificationRecord records the checks the verify Job ran.
type VerificationRecord struct {
	LayerCheck    string `json:"layerCheck"`
	ConfigCheck   string `json:"configCheck"`
	PostPatchScan string `json:"postPatchScan"`
}

// Envelope is a DSSE envelope. JSON encodes the byte slices as base64, as DSSE asks for.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     []byte      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}

// Signature is one DSSE signature.
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   []byte `json:"sig"`
}

// pae is the DSSE pre-authentication encoding.
func pae(payload []byte) []byte {
	return fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(PayloadType), PayloadType, len(payload), payload)
}

// Sign marshals and signs a statement about the index name@sha256:hex.
func Sign(name, hexDigest string, p Predicate, priv ed25519.PrivateKey) ([]byte, error) {
	payload, err := json.Marshal(Statement{
		Type: StatementType, PredicateType: PredicateType, Predicate: p,
		Subject: []Subject{{Name: name, Digest: map[string]string{"sha256": hexDigest}}},
	})
	if err != nil {
		return nil, err
	}
	keyID := sha256.Sum256(priv[ed25519.PrivateKeySize-ed25519.PublicKeySize:])
	return json.Marshal(Envelope{PayloadType: PayloadType, Payload: payload, Signatures: []Signature{
		{KeyID: hex.EncodeToString(keyID[:8]), Sig: ed25519.Sign(priv, pae(payload))},
	}})
}

// Verify checks that an envelope is signed with a trusted public key and is about the index with this digest, and
// returns what it says.
func Verify(envelope []byte, pub ed25519.PublicKey, digest string) (*Predicate, error) {
	if len(pub) != ed25519.PublicKeySize {
		// ed25519.Verify panics on a key of the wrong size, such as no key in report-only mode.
		return nil, errors.New("no trusted public key configured")
	}
	var env Envelope
	if err := json.Unmarshal(envelope, &env); err != nil {
		return nil, fmt.Errorf("parsing envelope: %w", err)
	}
	signed := func(s Signature) bool { return ed25519.Verify(pub, pae(env.Payload), s.Sig) }
	if env.PayloadType != PayloadType || !slices.ContainsFunc(env.Signatures, signed) {
		return nil, fmt.Errorf("no valid signature from the trusted key on a payload of type %q", env.PayloadType)
	}
	var st Statement
	if err := json.Unmarshal(env.Payload, &st); err != nil {
		return nil, fmt.Errorf("parsing statement: %w", err)
	}
	if st.Type != StatementType || st.PredicateType != PredicateType {
		return nil, fmt.Errorf("unexpected statement type %q / predicate %q", st.Type, st.PredicateType)
	}
	if len(st.Subject) != 1 || "sha256:"+st.Subject[0].Digest["sha256"] != digest {
		return nil, fmt.Errorf("the statement isn't about %s", digest)
	}
	return &st.Predicate, nil
}

// GenerateKey writes a new key pair to a directory, as signing.key and signing.pub.
func GenerateKey(dir string) error {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	privateDER, privateErr := x509.MarshalPKCS8PrivateKey(private)
	publicDER, publicErr := x509.MarshalPKIXPublicKey(public)
	if err := errors.Join(privateErr, publicErr); err != nil {
		return err
	}
	// One after the other: a new public key next to an old private key would make every later signature worthless.
	if err := os.WriteFile(filepath.Join(dir, "signing.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "signing.pub"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}), 0o644) //nolint:gosec // it's public
}

// ReadPrivateKey reads a PEM ed25519 private key.
func ReadPrivateKey(path string) (ed25519.PrivateKey, error) {
	return readKey[ed25519.PrivateKey](path, x509.ParsePKCS8PrivateKey)
}

// ReadPublicKey reads a PEM ed25519 public key.
func ReadPublicKey(path string) (ed25519.PublicKey, error) {
	return readKey[ed25519.PublicKey](path, x509.ParsePKIXPublicKey)
}

func readKey[K ed25519.PrivateKey | ed25519.PublicKey](path string, parse func([]byte) (any, error)) (K, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the path is configuration
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s has no PEM block", path)
	}
	parsed, err := parse(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	key, ok := parsed.(K)
	if !ok {
		return nil, fmt.Errorf("%s has a %T, not an ed25519 key", path, parsed)
	}
	return key, nil
}
