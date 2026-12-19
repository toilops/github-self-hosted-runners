package secret

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	r, err := Parse("systemd-creds:ghsr-app-key")
	if err != nil || r.Store != Systemd || r.Name != "ghsr-app-key" || r.String() != "systemd-creds:ghsr-app-key" {
		t.Fatalf("%+v %v", r, err)
	}
	for _, bad := range []string{"ghsr-app-key", "vault:x", "keychain:", "keychain:../x", "keychain:a b", "systemd-creds:-x"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
}

// fakeKeychain is `security` backed by a map.
type fakeKeychain struct{ items map[string]string }

func (f *fakeKeychain) run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if name != "security" {
		return nil, errors.New("unexpected " + name)
	}
	switch args[0] {
	case "-i":
		fields := strings.Fields(string(stdin))
		get := func(flag string) string {
			for i, f := range fields {
				if f == flag {
					return fields[i+1]
				}
			}
			return ""
		}
		if fields[0] != "add-generic-password" || get("-s") != KeychainService {
			return nil, errors.New("bad command " + string(stdin))
		}
		f.items[get("-a")] = get("-w")
		return nil, nil
	case "find-generic-password":
		if strings.Contains(strings.Join(args, " "), "-w") {
			v, ok := f.items[args[4]]
			if !ok {
				return nil, ErrNotFound
			}
			return []byte(v + "\n"), nil
		}
	case "delete-generic-password":
		if _, ok := f.items[args[4]]; !ok {
			return nil, ErrNotFound
		}
		delete(f.items, args[4])
		return nil, nil
	}
	return nil, errors.New("unexpected " + strings.Join(args, " "))
}

func TestKeychainRoundTrip(t *testing.T) {
	kc := &fakeKeychain{items: map[string]string{}}
	s := &Store{Run: kc.run}
	ctx := context.Background()
	r := Ref{Keychain, "ghsr-app-key"}
	pem := "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----\n"
	if err := s.Write(ctx, r, []byte(pem)); err != nil {
		t.Fatal(err)
	}
	if got := kc.items["ghsr-app-key"]; got != base64.StdEncoding.EncodeToString([]byte(pem)) {
		t.Errorf("stored %q", got)
	}
	got, err := s.Read(ctx, r)
	if err != nil || string(got) != pem {
		t.Fatalf("read %q %v", got, err)
	}
	if err := s.Delete(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(ctx, r); !errors.Is(err, ErrNotFound) {
		t.Errorf("read after delete: %v", err)
	}
}

func TestSystemdRead(t *testing.T) {
	dir := t.TempDir()
	creds := filepath.Join(dir, "creds")
	os.MkdirAll(creds, 0o700)
	os.WriteFile(filepath.Join(creds, "ghsr-app-key"), []byte("decrypted"), 0o600)
	env := map[string]string{"CREDENTIALS_DIRECTORY": creds}
	var calls []string
	euid := 1000
	s := &Store{
		CredDir: filepath.Join(dir, "store"),
		Getenv:  func(k string) string { return env[k] },
		Geteuid: func() int { return euid },
		Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return []byte("by systemd-creds"), nil
		},
	}
	ctx := context.Background()
	r := Ref{Systemd, "ghsr-app-key"}

	// Inside the service: systemd already decrypted it.
	if got, err := s.Read(ctx, r); err != nil || string(got) != "decrypted" {
		t.Fatalf("in service: %q %v", got, err)
	}
	// Outside, nothing imported.
	env = nil
	if _, err := s.Read(ctx, r); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	os.MkdirAll(s.CredDir, 0o700)
	os.WriteFile(filepath.Join(s.CredDir, "ghsr-app-key"), []byte("ciphertext"), 0o600)
	// Not root: can't decrypt.
	if _, err := s.Read(ctx, r); err == nil || !strings.Contains(err.Error(), "root") {
		t.Errorf("non-root: %v", err)
	}
	euid = 0
	if got, err := s.Read(ctx, r); err != nil || string(got) != "by systemd-creds" {
		t.Fatalf("root: %q %v", got, err)
	}
	if want := "systemd-creds decrypt --name=ghsr-app-key " + filepath.Join(s.CredDir, "ghsr-app-key") + " -"; calls[0] != want {
		t.Errorf("call %q, want %q", calls[0], want)
	}
}

func TestSystemdWrite(t *testing.T) {
	dir := t.TempDir()
	var stdin []byte
	var args []string
	euid := 1000
	s := &Store{
		CredDir: filepath.Join(dir, "store"),
		Geteuid: func() int { return euid },
		Run: func(_ context.Context, in []byte, _ string, a ...string) ([]byte, error) {
			stdin, args = in, a
			return nil, os.WriteFile(a[len(a)-1], []byte("ciphertext"), 0o644)
		},
	}
	r := Ref{Systemd, "ghsr-app-key"}
	if err := s.Write(context.Background(), r, []byte("secret")); err == nil {
		t.Error("non-root write allowed")
	}
	euid = 0
	if err := s.Write(context.Background(), r, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if string(stdin) != "secret" || args[0] != "encrypt" || args[1] != "--name=ghsr-app-key" || args[2] != "-" {
		t.Errorf("encrypt called with %q stdin %q", args, stdin)
	}
	fi, err := os.Stat(filepath.Join(s.CredDir, "ghsr-app-key"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credential file %v %v", fi, err)
	}
	if err := s.Delete(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

// TestRealKeychain uses the real login keychain on macOS CI runners.
func TestRealKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("CI") == "" {
		t.Skip("macOS CI only")
	}
	s := &Store{}
	ctx := context.Background()
	r := Ref{Keychain, "ghsr-test-" + strings.ReplaceAll(t.Name(), "/", "-")}
	t.Cleanup(func() { s.Delete(ctx, r) })
	want := "-----BEGIN RSA PRIVATE KEY-----\nline one\nline two\n-----END RSA PRIVATE KEY-----\n"
	if err := s.Write(ctx, r, []byte(want)); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(ctx, r)
	if err != nil || string(got) != want {
		t.Fatalf("read %q %v", got, err)
	}
	if err := s.Write(ctx, r, []byte("replaced")); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Read(ctx, r); string(got) != "replaced" {
		t.Errorf("after replace: %q", got)
	}
	if err := s.Delete(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(ctx, r); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete: %v", err)
	}
}

// TestRealSystemdCreds encrypts and decrypts with the host's systemd-creds
// when running as root (skipped otherwise).
func TestRealSystemdCreds(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/usr/bin/systemd-creds"); err != nil {
		t.Skip("no systemd-creds")
	}
	s := &Store{CredDir: t.TempDir(), Getenv: func(string) string { return "" }}
	r := Ref{Systemd, "ghsr-test"}
	want := "-----BEGIN RSA PRIVATE KEY-----\nx\n-----END RSA PRIVATE KEY-----\n"
	if err := s.Write(context.Background(), r, []byte(want)); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(context.Background(), r)
	if err != nil || string(got) != want {
		t.Fatalf("read %q %v", got, err)
	}
}
