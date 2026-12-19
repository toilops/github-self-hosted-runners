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
	"strconv"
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
	CredDir  string
	Getenv   func(string) string
	Geteuid  func() int
	LookPath func(string) (string, error)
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
		data, err := s.run(ctx, nil, "systemd-creds", "decrypt", "--name="+r.Name, path, "-")
		if err != nil {
			return nil, fmt.Errorf("%w\nif this machine's TPM or /var/lib/systemd/credential.secret changed (new board, reinstall, cleared TPM), the credential can't be decrypted here any more: import the key again", err)
		}
		return data, nil
	case Keychain:
		head, err := s.keychainGet(ctx, r.Name)
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("%s: %w in the login keychain (import it with: ghsr secret import <file> --name %s)", r, ErrNotFound, r.Name)
		}
		if err != nil {
			return nil, err
		}
		n, first, err := parseHead(head)
		if err != nil {
			return nil, fmt.Errorf("%s: keychain item is not one ghsr wrote", r)
		}
		var b strings.Builder
		b.WriteString(first)
		for i := 1; i < n; i++ {
			part, err := s.keychainGet(ctx, partName(r.Name, i))
			if err != nil {
				return nil, fmt.Errorf("%s: part %d of %d: %w", r, i+1, n, err)
			}
			b.WriteString(part)
		}
		data, err := base64.StdEncoding.DecodeString(b.String())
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
		if err := s.CheckSystemd(ctx); err != nil {
			return err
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
		// the process list. Its line reader splits long lines (about 4 KB),
		// so the base64 value is stored in parts of keychainChunk chars:
		// the item <name> holds "ghsr:<parts>:<first part>", and <name>.part<i>
		// the rest.
		oldParts := 0
		if head, err := s.keychainGet(ctx, r.Name); err == nil {
			oldParts, _, _ = parseHead(head)
		}
		enc := base64.StdEncoding.EncodeToString(data)
		var chunks []string
		for len(enc) > keychainChunk {
			chunks, enc = append(chunks, enc[:keychainChunk]), enc[keychainChunk:]
		}
		chunks = append(chunks, enc)
		var cmds strings.Builder
		for i, c := range chunks {
			account := partName(r.Name, i)
			if i == 0 {
				c = fmt.Sprintf("%s%d:%s", headPrefix, len(chunks), c)
			}
			fmt.Fprintf(&cmds, "add-generic-password -U -s %s -a %s -l %s -D %s -w %s\n", KeychainService, account, "ghsr:"+account, "ghsr-secret", c)
		}
		if _, err := s.run(ctx, []byte(cmds.String()), "security", "-i"); err != nil {
			return err
		}
		for i := len(chunks); i < oldParts; i++ {
			_, _ = s.run(ctx, nil, "security", "delete-generic-password", "-s", KeychainService, "-a", partName(r.Name, i))
		}
		return nil
	}
	return fmt.Errorf("unknown secret store %q", r.Store)
}

// keychainChunk is the most base64 characters ghsr puts in one keychain
// item, well under security -i's line limit.
const keychainChunk = 2048

const headPrefix = "ghsr:"

func partName(name string, i int) string {
	if i == 0 {
		return name
	}
	return fmt.Sprintf("%s.part%d", name, i)
}

// parseHead reads "ghsr:<parts>:<first part>".
func parseHead(head string) (parts int, first string, err error) {
	rest, ok := strings.CutPrefix(head, headPrefix)
	if !ok {
		return 0, "", errors.New("no ghsr header")
	}
	n, first, ok := strings.Cut(rest, ":")
	parts, err = strconv.Atoi(n)
	if !ok || err != nil || parts < 1 || parts > 64 {
		return 0, "", errors.New("bad ghsr header")
	}
	return parts, first, nil
}

func (s *Store) keychainGet(ctx context.Context, account string) (string, error) {
	out, err := s.run(ctx, nil, "security", "find-generic-password", "-s", KeychainService, "-a", account, "-w")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// MinSystemd is the first systemd with systemd-creds and
// LoadCredentialEncrypted=.
const MinSystemd = 250

var systemdVersionRE = regexp.MustCompile(`^systemd (\d+)`)

// CheckSystemd reports whether this host can use systemd credentials.
func (s *Store) CheckSystemd(ctx context.Context) error {
	look := s.LookPath
	if look == nil {
		look = exec.LookPath
	}
	hint := "keep the key in a chmod 600 file (private_key_file) instead"
	out, err := s.run(ctx, nil, "systemctl", "--version")
	if err != nil {
		return fmt.Errorf("systemd credentials need systemd %d or later, and systemctl isn't working here (%v); %s", MinSystemd, err, hint)
	}
	m := systemdVersionRE.FindSubmatch(out)
	if m == nil {
		return fmt.Errorf("can't tell the systemd version from %q; %s", firstLine(out), hint)
	}
	if v, _ := strconv.Atoi(string(m[1])); v < MinSystemd {
		return fmt.Errorf("systemd credentials need systemd %d or later (Ubuntu 24.04, Debian 12, RHEL 9); this host has %d; %s", MinSystemd, v, hint)
	}
	if _, err := look("systemd-creds"); err != nil {
		return fmt.Errorf("systemd-creds isn't installed; %s", hint)
	}
	return nil
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(string(b), "\n")
	return line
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
		parts := 1
		if head, err := s.keychainGet(ctx, r.Name); err == nil {
			if n, _, err := parseHead(head); err == nil {
				parts = n
			}
		}
		_, err := s.run(ctx, nil, "security", "delete-generic-password", "-s", KeychainService, "-a", r.Name)
		for i := 1; i < parts; i++ {
			_, _ = s.run(ctx, nil, "security", "delete-generic-password", "-s", KeychainService, "-a", partName(r.Name, i))
		}
		return err
	}
	return fmt.Errorf("unknown secret store %q", r.Store)
}
