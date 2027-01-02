// Package secrets keeps each secret in one file that systemd encrypts with the
// host key. Only root can read that key, so only root can use the store.
//
// systemd uses AES-256-GCM there and no public-key step, so a stolen copy
// stays safe from a quantum computer too.
package secrets

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/atomicfile"
	"github.com/nogo/herald/internal/config"
)

// Store is a directory with one encrypted file per secret: STACK/NAME.
type Store struct{ dir string }

// NewStore returns the store under Herald's root-only data directory.
func NewStore(dataDir string) *Store {
	return &Store{dir: filepath.Join(dataDir, "secrets")}
}

// Path is the encrypted file of key. A native unit loads it directly.
func (s *Store) Path(key string) (string, error) {
	// The key becomes a path that root opens, and the worker may supply it.
	if !config.ValidSecretKey(key) {
		return "", fmt.Errorf("secret key %q: write STACK/NAME, with letters, digits, '_', '-' or '.' in NAME", key)
	}
	return filepath.Join(s.dir, key), nil
}

// Set adds or replaces a secret.
func (s *Store) Set(ctx context.Context, key, value string) error {
	return s.write(ctx, key, value, os.Rename)
}

// SetIfAbsent reports whether it wrote the value. It never replaces one.
func (s *Store) SetIfAbsent(ctx context.Context, key, value string) (bool, error) {
	err := s.write(ctx, key, value, os.Link) // unlike a rename, a link fails if the file exists
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) write(ctx context.Context, key, value string, publish func(from, to string) error) error {
	path, err := s.Path(key)
	if err != nil {
		return err
	}
	// The host key alone, never the TPM: a TPM cannot move to a new machine,
	// and the backup could not be read there. The embedded name stays empty,
	// because an app may load the secret under a name of its own.
	sealed, err := creds(ctx, value, "encrypt", "--with-key=host", "--name=", "-", "-")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := atomicfile.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("storing secret %s: %w", key, err)
	}
	f, err := os.CreateTemp(dir, ".next-")
	if err != nil {
		return fmt.Errorf("storing secret %s: %w", key, err)
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(sealed); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = publish(f.Name(), path)
	}
	if err == nil {
		err = atomicfile.SyncDir(dir)
	}
	if err != nil {
		return fmt.Errorf("storing secret %s: %w", key, err)
	}
	return nil
}

// Get decrypts one secret.
func (s *Store) Get(ctx context.Context, key string) (string, error) {
	path, err := s.Path(key)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err != nil {
		return "", missing(key, err)
	}
	value, err := creds(ctx, "", "decrypt", path, "-")
	if err != nil {
		return "", fmt.Errorf("reading secret %s: %w", key, err)
	}
	return string(value), nil
}

// List returns all keys in order.
func (s *Store) List() ([]string, error) {
	files, err := filepath.Glob(filepath.Join(s.dir, "*", "*"))
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, file := range files {
		// Skips a temporary file that a crash left behind.
		if key, err := filepath.Rel(s.dir, file); err == nil && config.ValidSecretKey(key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

// Delete removes a secret. It is an error if the key does not exist.
func (s *Store) Delete(key string) error {
	path, err := s.Path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return missing(key, err)
	}
	return atomicfile.SyncDir(filepath.Dir(path))
}

// Ensure checks that a stack has every secret, and creates the missing ones that
// Herald may create.
func (s *Store) Ensure(ctx context.Context, stack string, wanted config.Secrets) error {
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		key := stack + "/" + name
		path, err := s.Path(key)
		if err != nil {
			return err
		}
		_, err = os.Stat(path)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) || wanted[name] == config.Manual {
			return missing(key, err)
		}
		value, err := Generate(wanted[name], 0)
		if err != nil {
			return fmt.Errorf("generating secret %s: %w", key, err)
		}
		written, err := s.SetIfAbsent(ctx, key, value)
		if err != nil {
			return err
		}
		if written {
			slog.Info("generated secret", "key", key)
		}
	}
	return nil
}

// Values returns the decrypted value for each name, see Ensure.
func (s *Store) Values(ctx context.Context, stack string, wanted config.Secrets) (map[string]string, error) {
	if err := s.Ensure(ctx, stack, wanted); err != nil {
		return nil, err
	}
	values := map[string]string{}
	for name := range wanted {
		value, err := s.Get(ctx, stack+"/"+name)
		if err != nil {
			return nil, err
		}
		values[name] = value
	}
	return values, nil
}

func missing(key string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("secret %s does not exist; create it with sudo herald secret set %s", key, key)
	}
	return fmt.Errorf("secret %s: %w", key, err)
}

// creds runs systemd-creds. Values travel over pipes, never in an argument.
func creds(ctx context.Context, in string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "systemd-creds", args...)
	c.Stdin = strings.NewReader(in)
	out, err := c.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return nil, fmt.Errorf("systemd-creds %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
	}
	if err != nil {
		return nil, fmt.Errorf("systemd-creds %s: %w", args[0], err)
	}
	return out, nil
}

// Generate returns a random value. n counts random bytes for base64 and hex,
// and characters for alphanumeric. Zero means 32, and 16 is the minimum.
func Generate(encoding string, n int) (string, error) {
	if n <= 0 {
		n = 32
	}
	n = max(n, 16)
	switch encoding {
	case "base64", "hex":
		buf := make([]byte, n)
		rand.Read(buf)
		if encoding == "hex" {
			return hex.EncodeToString(buf), nil
		}
		return base64.StdEncoding.EncodeToString(buf), nil
	case "alphanumeric":
		const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		out := make([]byte, 0, n)
		buf := make([]byte, n)
		for len(out) < n {
			rand.Read(buf)
			for _, b := range buf {
				// Bytes from 248 up would favour the first letters: 248 = 4*62.
				if b < 248 && len(out) < n {
					out = append(out, alphabet[int(b)%len(alphabet)])
				}
			}
		}
		return string(out), nil
	}
	return "", fmt.Errorf("unknown generate encoding %q", encoding)
}
