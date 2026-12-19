package cli

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
)

// memKeychain fakes `security` for the keychain store.
func memKeychain() *secret.Store {
	items := map[string]string{}
	return &secret.Store{Run: func(_ context.Context, stdin []byte, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "-i":
			for _, line := range strings.Split(strings.TrimSpace(string(stdin)), "\n") {
				f := strings.Fields(line)
				items[f[5]] = f[len(f)-1] // -a NAME ... -w VALUE
			}
			return nil, nil
		case "find-generic-password":
			if v, ok := items[args[4]]; ok {
				return []byte(v), nil
			}
			return nil, secret.ErrNotFound
		}
		return nil, errors.New("unexpected")
	}}
}

func writeKey(t *testing.T, path string) []byte {
	t.Helper()
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSecretImportRewritesConfig(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "app key.pem")
	key := writeKey(t, keyPath)
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte(`# my runners
auth:
  github_app:
    app_id: 1
    installation_id: 2
    private_key_file: "app key.pem"   # relative to this file
runners:
  - {name: app, repository: o/r, labels: [x]}
`), 0o600)

	var out strings.Builder
	a := &app{out: &out, errOut: &out, secrets: memKeychain()}
	if err := runApp(a, "-c", cfg, "secret", "import", keyPath, "--store", "keychain", "--remove-source"); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	got, _ := os.ReadFile(cfg)
	if !strings.Contains(string(got), `    private_key_secret: keychain:ghsr-app-key   # was private_key_file: app key.pem`) || !strings.HasPrefix(string(got), "# my runners\n") {
		t.Errorf("config:\n%s", got)
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", fi.Mode())
	}
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("source not removed: %v", err)
	}
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	back, where, err := a.appKey(c)
	if err != nil || string(back) != string(key) || where != "keychain:ghsr-app-key" {
		t.Errorf("appKey: %q %v", where, err)
	}
}

func TestSecretImportToken(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	os.WriteFile(tok, []byte("github_pat_abc\n"), 0o600)
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("auth:\n  token:\n    file: token\nrunners:\n  - {name: app, repository: o/r, labels: [x]}\n"), 0o600)
	var out strings.Builder
	st := memKeychain()
	a := &app{out: &out, errOut: &out, secrets: st}
	if err := runApp(a, "-c", cfg, "secret", "import", tok, "--store", "keychain"); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Auth.Token.Secret != "keychain:ghsr-token" {
		t.Errorf("token %+v", c.Auth.Token)
	}
	if got, _, err := a.token(c); err != nil || got != "github_pat_abc" {
		t.Errorf("token %q %v", got, err)
	}
	if _, err := os.Stat(tok); err != nil {
		t.Error("source removed without --remove-source")
	}
}

func TestSecretImportLeavesUnrelatedConfig(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "other.pem")
	writeKey(t, keyPath)
	cfg := filepath.Join(dir, "config.yaml")
	orig := "auth:\n  github_app: {app_id: 1, installation_id: 2, private_key_file: app.pem}\nrunners:\n  - {name: app, repository: o/r, labels: [x]}\n"
	os.WriteFile(cfg, []byte(orig), 0o600)
	var out strings.Builder
	a := &app{out: &out, errOut: &out, secrets: memKeychain()}
	if err := runApp(a, "-c", cfg, "secret", "import", keyPath, "--store", "keychain", "--remove-source"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(cfg); string(got) != orig {
		t.Errorf("config changed:\n%s", got)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Error("removed a source the config still points at")
	}
	if !strings.Contains(out.String(), "private_key_secret: keychain:ghsr-app-key") {
		t.Errorf("no instructions:\n%s", &out)
	}
}

func TestSecretImportRejectsJunk(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "junk")
	os.WriteFile(p, []byte("two words\n"), 0o600)
	a := &app{out: &strings.Builder{}, errOut: &strings.Builder{}, secrets: memKeychain()}
	if err := runApp(a, "-c", filepath.Join(dir, "c.yaml"), "secret", "import", p, "--store", "keychain"); err == nil {
		t.Error("imported junk")
	}
	os.WriteFile(p, []byte("-----BEGIN RSA PRIVATE KEY-----\nnope\n-----END RSA PRIVATE KEY-----\n"), 0o600)
	if err := runApp(a, "-c", filepath.Join(dir, "c.yaml"), "secret", "import", p, "--store", "keychain"); err == nil {
		t.Error("imported a broken key")
	}
}

func runApp(a *app, args ...string) error {
	cmd := a.root()
	cmd.SetArgs(args)
	return cmd.ExecuteContext(context.Background())
}

// H1: under sudo the rewritten config keeps its owner. Needs root (CI runs
// it under sudo).
func TestRewriteKeepsOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	key := filepath.Join(dir, "app.pem")
	writeKey(t, key)
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("auth:\n  github_app:\n    app_id: 1\n    installation_id: 2\n    private_key_file: app.pem\nrunners:\n  - {name: app, repository: o/r, labels: [x]}\n"), 0o600)
	if err := os.Chown(cfg, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	// Through a symlink: the target is rewritten, the link stays a link.
	link := filepath.Join(dir, "link.yaml")
	os.Symlink(cfg, link)
	ok, err := rewriteConfigRef(link, key, "systemd-creds:ghsr-app-key")
	if err != nil || !ok {
		t.Fatalf("rewrite: %v %v", ok, err)
	}
	fi, _ := os.Stat(cfg)
	st := fi.Sys().(*syscall.Stat_t)
	if st.Uid != 65534 || st.Gid != 65534 || fi.Mode().Perm() != 0o600 {
		t.Errorf("owner %d:%d mode %v", st.Uid, st.Gid, fi.Mode())
	}
	if lfi, _ := os.Lstat(link); lfi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink replaced by a file")
	}
	if data, _ := os.ReadFile(cfg); !strings.Contains(string(data), "private_key_secret: systemd-creds:ghsr-app-key") {
		t.Errorf("config:\n%s", data)
	}
}

func TestWipeRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	os.WriteFile(target, []byte("keep me"), 0o600)
	link := filepath.Join(dir, "link")
	os.Symlink(target, link)
	if err := wipe(link); err == nil {
		t.Error("wiped through a symlink")
	}
	if data, _ := os.ReadFile(target); string(data) != "keep me" {
		t.Errorf("target changed: %q", data)
	}
	if err := wipe(target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Error("not removed")
	}
}

func TestSecretDeleteRefusesWhileUsed(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: keychain:ghsr-app-key}}\nrunners:\n  - {name: app, repository: o/r, labels: [x]}\n"), 0o600)
	st := memKeychain()
	deleted := false
	run := st.Run
	st.Run = func(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
		if args[0] == "delete-generic-password" {
			deleted = true
			return nil, nil
		}
		return run(ctx, in, name, args...)
	}
	a := &app{out: &strings.Builder{}, errOut: &strings.Builder{}, secrets: st}
	if err := runApp(a, "-c", cfg, "secret", "delete", "--store", "keychain"); err == nil || !strings.Contains(err.Error(), "still uses") || deleted {
		t.Errorf("deleted a secret in use: %v", err)
	}
	if err := runApp(a, "-c", cfg, "secret", "delete", "--store", "keychain", "--force"); err != nil || !deleted {
		t.Errorf("--force: %v", err)
	}
}
