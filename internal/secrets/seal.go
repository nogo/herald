package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// sealedKeyFile holds the master key encrypted with systemd-creds. It is bound
// to this machine (TPM2 where present, else the host key), so a copy of the
// data dir is useless elsewhere. The daemon's store is scoped to the herald
// user, so it decrypts without root; the helper's store has system scope, so
// only root decrypts it.
const sealedKeyFile = "age.key.cred"

// credName is embedded in the credential and checked on decrypt, so a
// credential sealed for another purpose cannot pose as the master key.
const credName = "age.key"

// credTimeout bounds one systemd-creds call; the TPM can be slow, not hung.
const credTimeout = 30 * time.Second

// KeyState reports which forms of the master key exist on disk. Both true
// means the operator sealed the key and has not yet removed the plaintext.
func (s *Store) KeyState() (plaintext, sealed bool) {
	if s.remote != nil {
		return false, false // the helper's key is not this process's to see
	}
	_, perr := os.Stat(s.keyPath)
	return perr == nil, s.sealed()
}

func (s *Store) sealed() bool {
	_, err := os.Stat(s.sealedPath)
	return err == nil
}

// IsRemote reports whether calls go to the herald helper.
func (s *Store) IsRemote() bool { return s.remote != nil }

// SealedKeyPath is where Seal writes the sealed master key.
func (s *Store) SealedKeyPath() string { return s.sealedPath }

// KeyPath is the plaintext master key.
func (s *Store) KeyPath() string { return s.keyPath }

// Seal encrypts the plaintext master key with systemd-creds into
// age.key.cred. It decrypts the result and compares it with the plaintext
// before it renames it into place, so a credential that cannot be read back
// never replaces a working key. It never deletes age.key: removing it is
// the operator's step, after an offline backup.
func (s *Store) Seal(ctx context.Context) error {
	if s.remote != nil {
		return errors.New("the store is held by the herald helper; seal its key with: sudo herald helper seal-key")
	}
	key, err := os.ReadFile(s.keyPath)
	if err != nil {
		return fmt.Errorf("reading age key %s: %w", s.keyPath, err)
	}
	tmp := s.sealedPath + ".tmp"
	defer os.Remove(tmp)
	// systemd-creds creates the output itself; a stale temp file would make it fail.
	os.Remove(tmp)

	cctx, cancel := context.WithTimeout(ctx, credTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "systemd-creds", s.credArgs("encrypt", "-", tmp)...)
	cmd.Stdin = bytes.NewReader(key)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sealing age key with systemd-creds (needs systemd 256 or later): %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		return fmt.Errorf("restricting sealed key permissions: %w", err)
	}

	back, err := s.unseal(tmp)
	if err != nil {
		return fmt.Errorf("verifying sealed key: %w", err)
	}
	if !bytes.Equal(bytes.TrimSpace(back), bytes.TrimSpace(key)) {
		return errors.New("verifying sealed key: decrypted credential differs from age.key; nothing changed")
	}
	if err := os.Rename(tmp, s.sealedPath); err != nil {
		return fmt.Errorf("installing sealed key: %w", err)
	}
	return nil
}

// credArgs builds a systemd-creds call in the store's scope: --user binds the
// credential to the calling user as well as the machine.
func (s *Store) credArgs(verb, in, out string) []string {
	args := []string{verb}
	if !s.systemScope {
		args = append(args, "--user")
	}
	return append(args, "--name="+credName, in, out)
}

// unseal decrypts a sealed master key. The plaintext only travels over
// stdout, never through argv or a file.
func (s *Store) unseal(path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), credTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemd-creds", s.credArgs("decrypt", path, "-")...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("decrypting sealed age key %s as this user (run herald as the user that sealed it): %w: %s", path, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}
