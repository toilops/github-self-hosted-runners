package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/service"
)

func TestCheckNotReplaceable(t *testing.T) {
	me := uint32(os.Getuid())
	trusted := []uint32{0, me}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkNotReplaceable(root, trusted); err != nil {
		t.Skipf("the temp directory itself isn't safe here: %v", err)
	}
	safe, open := filepath.Join(root, "safe"), filepath.Join(root, "open")
	for _, d := range []string{safe, open} {
		os.Mkdir(d, 0o755)
		os.WriteFile(filepath.Join(d, "ghsr"), nil, 0o755)
	}
	os.Chmod(open, 0o777)
	os.Symlink("../open/ghsr", filepath.Join(safe, "to-open"))
	os.Symlink(filepath.Join(safe, "ghsr"), filepath.Join(safe, "to-safe"))
	os.WriteFile(filepath.Join(safe, "loose"), nil, 0o755)
	os.Chmod(filepath.Join(safe, "loose"), 0o757)
	os.Symlink("loop", filepath.Join(safe, "loop"))

	for path, bad := range map[string]string{
		"safe/ghsr": "", "safe/to-safe": "",
		"open/ghsr": "/open is writable by everyone", "safe/to-open": "/open is writable by everyone",
		"safe/loose": "/loose is writable by everyone",
	} {
		err := checkNotReplaceable(filepath.Join(root, path), trusted)
		if bad == "" && err != nil || bad != "" && (!isReplaceable(err) || !strings.Contains(err.Error(), bad)) {
			t.Errorf("%s: %v, want %q", path, err, bad)
		}
	}
	for _, path := range []string{"safe/loop", "safe/missing"} {
		if err := checkNotReplaceable(filepath.Join(root, path), trusted); err == nil || isReplaceable(err) {
			t.Errorf("%s: %v", path, err)
		}
	}
	// Someone else's file.
	other := uint32(54321)
	if me == 0 {
		os.Chown(filepath.Join(safe, "ghsr"), int(other), 0)
		if err := checkNotReplaceable(filepath.Join(safe, "ghsr"), trusted); !isReplaceable(err) {
			t.Errorf("owned by another account: %v", err)
		}
	} else if err := checkNotReplaceable(filepath.Join(safe, "ghsr"), []uint32{0}); !isReplaceable(err) {
		t.Errorf("owned by us, for a root service: %v", err)
	}
}

func TestOnlyTrustedMembers(t *testing.T) {
	const group = "root:x:0:\nstaff:x:50:\nadmin:x:60:alice\nops:x:70:root\nldap:x:80:nobody-here\n"
	const passwd = "root:x:0:0::/root:/bin/sh\nalice:x:1000:1000::/home/alice:/bin/sh\nbob:x:1001:90::/home/bob:/bin/sh\n"
	for gid, want := range map[uint32]bool{0: true, 50: true, 60: false, 70: true, 80: false, 90: false, 99: false} {
		if got := onlyTrustedMembers(group+"bobs:x:90:\n", passwd, gid, []uint32{0}); got != want {
			t.Errorf("group %d trusted: %v", gid, got)
		}
	}
}

// A system unit isn't installed for a binary another account can replace;
// a unit already installed that way is reported. User units don't care.
func TestServiceBinaryReplaceable(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {token: {file: token}}")
	e.as("root", 0)
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Fatal(err)
	}
	var asked []uint32
	e.host.binaryCheck = func(path string, trusted []uint32) error {
		asked = trusted
		return &replaceableError{path, "owned by uid 1000"}
	}
	if err := e.run(t, "-c", e.cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "/usr/local/bin") {
		t.Errorf("root unit installed: %v", err)
	}
	if err := e.run(t, "service", "status"); err != nil || !strings.Contains(e.out.String(), "warning: "+e.bin) {
		t.Errorf("status: %v\n%s", err, e.out)
	}
	os.Chmod(e.cfg, 0o644)
	os.Chmod(filepath.Join(e.dir, "token"), 0o644)
	if err := e.run(t, "-c", e.cfg, "service", "install", "--user", "ghsr"); err == nil {
		t.Error("--user ghsr unit installed")
	}
	if len(asked) != 2 || asked[1] != 4242 {
		t.Errorf("trusted accounts %v", asked)
	}
	os.Remove(filepath.Join(service.SystemUnitDir, "ghsr.service"))
	e.as("a", 1000)
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Errorf("user unit: %v", err)
	}
}

func TestBrewLink(t *testing.T) {
	prefix := t.TempDir()
	self := filepath.Join(prefix, "Caskroom", "ghsr", "0.2.0", "ghsr")
	os.MkdirAll(filepath.Dir(self), 0o755)
	os.WriteFile(self, nil, 0o755)
	if got := brewLink(self); got != self {
		t.Errorf("no link: %s", got)
	}
	link := filepath.Join(prefix, "bin", "ghsr")
	os.Mkdir(filepath.Dir(link), 0o755)
	os.Symlink(self, link)
	if got := brewLink(self); got != link {
		t.Errorf("got %s, want %s", got, link)
	}
}

func TestReadSmall(t *testing.T) {
	dir := t.TempDir()
	file, pipe, link := filepath.Join(dir, "f"), filepath.Join(dir, "p"), filepath.Join(dir, "l")
	os.WriteFile(file, []byte(strings.Repeat("x", 1000)), 0o600)
	os.Symlink(file, link)
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readSmall(file); err != nil || len(data) != 256 {
		t.Errorf("file: %d bytes, %v", len(data), err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, p := range []string{pipe, link} {
			if _, err := readSmall(p); err == nil {
				t.Errorf("read %s", p)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hung on a pipe")
	}
}
