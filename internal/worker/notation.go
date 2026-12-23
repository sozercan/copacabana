package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type notationKeys struct {
	Default string        `json:"default"`
	Keys    []notationKey `json:"keys"`
}

type notationKey struct {
	Name     string `json:"name"`
	KeyPath  string `json:"keyPath"`
	CertPath string `json:"certPath"`
}

// notationSign signs a pinned image with the Notation CLI, if the verify Job has a key for that. The signature is what a
// cluster image integrity policy (such as Gatekeeper with Ratify) checks at admission; the DSSE attestation remains the
// controller's own check.
func (w Worker) notationSign(ctx context.Context, pinned string) error {
	key := filepath.Join(w.Keys, "notation.key")
	if _, err := os.Stat(key); err != nil {
		return nil // signing with Notation is optional
	}
	home, err := os.MkdirTemp("", "notation")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(home) }()
	keys, err := json.Marshal(notationKeys{Default: "copa", Keys: []notationKey{{Name: "copa", KeyPath: key, CertPath: filepath.Join(w.Keys, "notation.crt")}}})
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "notation")
	if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, "signingkeys.json"), keys, 0o600), os.Setenv("XDG_CONFIG_HOME", home)); err != nil {
		return err
	}
	return run(ctx, "notation", "sign", "--key", "copa", fmt.Sprintf("--insecure-registry=%t", w.Registry.Insecure(pinned)), pinned)
}
