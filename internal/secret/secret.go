// Package secret keeps the GitHub App key or token encrypted at rest,
// instead of in a plain file: in systemd credentials on Linux (encrypted
// with the machine's TPM and/or a root-only host key, decrypted by systemd
// only for the ghsr service) or in the login keychain on macOS.
//
// A config refers to a secret as "<store>:<name>", for example
// "systemd-creds:ghsr-app-key" or "keychain:ghsr-app-key".
package secret

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Stores.
const (
	Systemd  = "systemd-creds"
	Keychain = "keychain"
)

// CredStoreDir is where ghsr keeps encrypted systemd credentials: the
// directory systemd itself searches for them.
const CredStoreDir = "/etc/credstore.encrypted"

// KeychainService is the keychain item's service (where) attribute; the
// secret's name is its account attribute.
const KeychainService = "ghsr"

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// Ref names a secret in a store.
type Ref struct {
	Store string
	Name  string
}

func (r Ref) String() string { return r.Store + ":" + r.Name }

// Parse reads "<store>:<name>".
func Parse(s string) (Ref, error) {
	store, name, ok := strings.Cut(s, ":")
	if !ok {
		return Ref{}, fmt.Errorf("secret %q: write it as %s:<name> or %s:<name>", s, Systemd, Keychain)
	}
	if store != Systemd && store != Keychain {
		return Ref{}, fmt.Errorf("secret %q: store must be %s or %s", s, Systemd, Keychain)
	}
	if !nameRE.MatchString(name) {
		return Ref{}, fmt.Errorf("secret %q: name may use letters, digits, '.', '_' and '-' (max 64)", s)
	}
	return Ref{Store: store, Name: name}, nil
}

// DefaultStore is the store for this OS.
func DefaultStore() string {
	if runtime.GOOS == "darwin" {
		return Keychain
	}
	return Systemd
}

// CredPath is the encrypted systemd credential file for a name.
func CredPath(name string) string { return filepath.Join(CredStoreDir, name) }

// Store reads and writes secrets. The zero value uses the real commands.
type Store struct {
	// Run runs a command with stdin and returns its stdout. Tests swap it.
	Run func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	// CredDir is the directory of encrypted systemd credentials (CredStoreDir).
	CredDir string
	Getenv  func(string) string
	Geteuid func() int
}

func (s *Store) run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if s.Run != nil {
		return s.Run(ctx, stdin, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && name == "security" && exit.ExitCode() == 44 {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%s %s: %s", name, firstWord(args), msg)
	}
	return stdout.Bytes(), nil
}

func firstWord(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func (s *Store) credPath(name string) string {
	dir := s.CredDir
	if dir == "" {
		dir = CredStoreDir
	}
	return filepath.Join(dir, name)
}

func (s *Store) getenv(k string) string {
	if s.Getenv != nil {
		return s.Getenv(k)
	}
	return os.Getenv(k)
}

func (s *Store) euid() int {
	if s.Geteuid != nil {
		return s.Geteuid()
	}
	return os.Geteuid()
}

// ErrNotFound means the store has no secret by that name.
var ErrNotFound = errors.New("secret not found")

// Read returns a secret.
//
// systemd-creds: inside the service, systemd has already decrypted it into
// $CREDENTIALS_DIRECTORY; outside it (ghsr doctor in a root shell) root
// decrypts it with systemd-creds.
func (s *Store) Read(ctx context.Context, r Ref) ([]byte, error) {
	switch r.Store {
	case Systemd:
		if dir := s.getenv("CREDENTIALS_DIRECTORY"); dir != "" {
			if data, err := os.ReadFile(filepath.Join(dir, r.Name)); err == nil {
				return data, nil
			}
		}
		path := s.credPath(r.Name)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w (import it with: sudo ghsr secret import <file> --name %s)", path, ErrNotFound, r.Name)
		}
		if s.euid() != 0 {
			return nil, fmt.Errorf("%s can only be decrypted by root or by the ghsr service (systemd loads it with LoadCredentialEncrypted=); run this with sudo, or through ghsr service", r)
		}
		return s.run(ctx, nil, "systemd-creds", "decrypt", "--name="+r.Name, path, "-")
	case Keychain:
		out, err := s.run(ctx, nil, "security", "find-generic-password", "-s", KeychainService, "-a", r.Name, "-w")
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("%s: %w in the login keychain (import it with: ghsr secret import <file> --name %s)", r, ErrNotFound, r.Name)
		}
		if err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
		if err != nil {
			return nil, fmt.Errorf("%s: keychain item is not one ghsr wrote", r)
		}
		return data, nil
	}
	return nil, fmt.Errorf("unknown secret store %q", r.Store)
}

// Write stores a secret, replacing one of the same name. The data never
// appears on a command line.
func (s *Store) Write(ctx context.Context, r Ref, data []byte) error {
	switch r.Store {
	case Systemd:
		if s.euid() != 0 {
			return errors.New("encrypting a systemd credential needs root: run this with sudo")
		}
		dir := filepath.Dir(s.credPath(r.Name))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		tmp := s.credPath("." + r.Name + ".tmp")
		defer os.Remove(tmp)
		// --name binds the ciphertext to this name: renaming the file
		// doesn't let it be loaded as another credential.
		if _, err := s.run(ctx, data, "systemd-creds", "encrypt", "--name="+r.Name, "-", tmp); err != nil {
			return err
		}
		if err := os.Chmod(tmp, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, s.credPath(r.Name))
	case Keychain:
		// security -i reads commands from stdin, keeping the value out of
		// the process list. Stored base64 so a PEM's newlines survive.
		cmd := fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -D %s -w %s\n",
			KeychainService, r.Name, "ghsr:"+r.Name, "ghsr-secret", base64.StdEncoding.EncodeToString(data))
		_, err := s.run(ctx, []byte(cmd), "security", "-i")
		return err
	}
	return fmt.Errorf("unknown secret store %q", r.Store)
}

// Delete removes a secret.
func (s *Store) Delete(ctx context.Context, r Ref) error {
	switch r.Store {
	case Systemd:
		err := os.Remove(s.credPath(r.Name))
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s: %w", s.credPath(r.Name), ErrNotFound)
		}
		return err
	case Keychain:
		_, err := s.run(ctx, nil, "security", "delete-generic-password", "-s", KeychainService, "-a", r.Name)
		return err
	}
	return fmt.Errorf("unknown secret store %q", r.Store)
}
