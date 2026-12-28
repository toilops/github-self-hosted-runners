package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// fakeUp stands in for the running ghsr up (pid 99, as recCmd reports).
type fakeUp struct {
	mu      sync.Mutex
	path    string
	signals int
	// onSignal is called for the first SIGUSR1.
	onSignal func()
	gone     bool
}

func (f *fakeUp) kill(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pid != 99 {
		return fmt.Errorf("signalled pid %d", pid)
	}
	if f.gone {
		return syscall.ESRCH
	}
	if sig == syscall.SIGUSR1 {
		f.signals++
		if f.onSignal != nil {
			f.onSignal()
		}
	}
	return nil
}

func (f *fakeUp) state(t *testing.T, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(f.path), 0o700)
	if err := os.WriteFile(f.path, []byte(s), 0o600); err != nil {
		t.Error(err)
	}
}

// newDrainEnv is an installed, running user service whose ghsr up can drain.
func newDrainEnv(t *testing.T) (*testEnv, *fakeUp) {
	t.Helper()
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {token: {file: token}}")
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Fatal(err)
	}
	e.rec.active, e.rec.calls = true, nil
	f := &fakeUp{path: drainPath(userStateDir(filepath.Join(e.dir, "home-a")), owner(e.cfg))}
	f.state(t, "99 ready\n")
	e.host.kill, e.host.drainPoll, e.host.drainReport = f.kill, time.Millisecond, time.Hour
	return e, f
}

func (e *testEnv) managerCall(verb string) bool {
	for _, c := range e.rec.calls {
		if c == "systemctl --user "+verb+" ghsr.service" {
			return true
		}
	}
	return false
}

func TestServiceDrain(t *testing.T) {
	for _, args := range [][]string{{"stop"}, {"restart"}, {"install", "--restart"}} {
		t.Run(args[0], func(t *testing.T) {
			e, f := newDrainEnv(t)
			verb := "restart"
			if args[0] == "stop" {
				verb = "stop"
			}
			f.onSignal = func() {
				if e.managerCall(verb) {
					t.Error("stopped before draining")
				}
				f.state(t, "99 drained\n")
			}
			if err := e.run(t, append([]string{"-c", e.cfg, "service", "--drain"}, args...)...); err == nil {
				t.Fatal("--drain accepted before the subcommand")
			}
			if err := e.run(t, append(append([]string{"-c", e.cfg, "service"}, args...), "--drain")...); err != nil {
				t.Fatal(err)
			}
			if f.signals != 1 || !e.managerCall(verb) {
				t.Errorf("%d signals, calls %q", f.signals, e.rec.calls)
			}
		})
	}
}

func TestServiceDrainTimeout(t *testing.T) {
	e, f := newDrainEnv(t)
	if err := e.run(t, "service", "restart", "--drain", "--timeout", "20ms"); err != nil {
		t.Fatal(err)
	}
	if f.signals != 1 || !e.managerCall("restart") || !strings.Contains(e.out.String(), "still running after 20ms") {
		t.Errorf("%d signals, calls %q\n%s", f.signals, e.rec.calls, e.out)
	}
}

// SIGUSR1 kills a ghsr that doesn't handle it, so without a state file from
// the running process nothing may be signalled or stopped.
func TestServiceDrainRefusesUnsupported(t *testing.T) {
	for name, content := range map[string]string{"no file": "", "another process": "98 ready\n"} {
		t.Run(name, func(t *testing.T) {
			e, f := newDrainEnv(t)
			os.Remove(f.path)
			if content != "" {
				f.state(t, content)
			}
			err := e.run(t, "service", "restart", "--drain")
			if err == nil || !strings.Contains(err.Error(), "can't drain") {
				t.Errorf("err = %v", err)
			}
			if f.signals != 0 || e.managerCall("restart") {
				t.Errorf("%d signals, calls %q", f.signals, e.rec.calls)
			}
		})
	}
}

func TestServiceDrainProcessExits(t *testing.T) {
	e, f := newDrainEnv(t)
	f.onSignal = func() { f.gone = true }
	err := e.run(t, "service", "stop", "--drain")
	if err == nil || !strings.Contains(err.Error(), "exited while draining") || e.managerCall("stop") {
		t.Errorf("err = %v, calls %q", err, e.rec.calls)
	}
}

func TestServiceDrainNotRunning(t *testing.T) {
	e, f := newDrainEnv(t)
	e.rec.active = false
	if err := e.run(t, "service", "restart", "--drain"); err != nil {
		t.Fatal(err)
	}
	if f.signals != 0 || !e.managerCall("restart") {
		t.Errorf("%d signals, calls %q", f.signals, e.rec.calls)
	}
}

func TestServiceDrainFlags(t *testing.T) {
	e, f := newDrainEnv(t)
	for _, args := range []string{"restart --timeout 5m", "stop --timeout 5m", "install --timeout 5m", "restart --drain --timeout -1s", "restart --drain --force", "install --drain --force"} {
		if err := e.run(t, append([]string{"-c", e.cfg, "service"}, strings.Fields(args)...)...); err == nil {
			t.Errorf("%s accepted", args)
		}
	}
	if f.signals != 0 {
		t.Error("signalled")
	}
}

func TestServiceDrainPath(t *testing.T) {
	e := newTestEnv(t)
	for user, dir := range map[string]string{"root": rootStateDir, "ghsr": filepath.Join(e.dir, "home-ghsr/.local/state/ghsr")} {
		u, _ := e.host.lookup(user)
		got := serviceDrainPaths(e.host, service.Spec{Kind: service.KindSystemdSystem, User: user, Home: u.HomeDir, Config: "/c.yaml"})
		if len(got) != 1 || filepath.Dir(got[0]) != dir {
			t.Errorf("%s: %s", user, got)
		}
	}
	// A service running as the caller may use the caller's state directory.
	u, _ := e.host.lookup("a")
	got := serviceDrainPaths(e.host, service.Spec{Kind: service.KindSystemdUser, Home: u.HomeDir, Config: "/c.yaml"})
	own, _ := stateDir()
	if len(got) != 2 || filepath.Dir(got[1]) != own {
		t.Errorf("own state dir missing: %s", got)
	}
}

// Root reads a file another account controls: it must not hang on a FIFO,
// follow a link or read without limit.
func TestReadDrainUntrusted(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	os.WriteFile(real, []byte("99 ready\n"), 0o600)
	if s, err := readDrain(real, 99); s != drainReady || err != nil {
		t.Fatalf("%q %v", s, err)
	}
	link, fifo, big := filepath.Join(dir, "link"), filepath.Join(dir, "fifo"), filepath.Join(dir, "big")
	os.Symlink(real, link)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(big, []byte(strings.Repeat("9", 1000)), 0o600)
	for _, p := range []string{link, fifo, dir} {
		if s, err := readDrain(p, 99); err == nil {
			t.Errorf("%s: read %q", p, s)
		}
	}
	if s, err := readDrain(big, 99); s != "" || err != nil {
		t.Errorf("big: %q %v", s, err)
	}
}

func TestServiceDrainReportsProgress(t *testing.T) {
	e, f := newDrainEnv(t)
	e.host.drainReport = time.Millisecond
	// The config is unreadable, so GitHub can't be asked about jobs.
	os.WriteFile(e.cfg, []byte("nonsense"), 0o600)
	if err := e.run(t, "service", "stop", "--drain", "--timeout", "50ms"); err != nil {
		t.Fatal(err)
	}
	if f.signals != 1 || !strings.Contains(e.out.String(), "still draining after") || !strings.Contains(e.out.String(), "couldn't ask GitHub") {
		t.Errorf("%s", e.out)
	}
}

func TestInstallDrainNote(t *testing.T) {
	e, f := newDrainEnv(t)
	for _, args := range [][]string{{"--drain"}, {"--drain", "--no-start"}} {
		if err := e.run(t, append([]string{"-c", e.cfg, "service", "install"}, args...)...); err != nil {
			t.Fatal(err)
		}
		if f.signals != 0 || !strings.Contains(e.out.String(), "--drain had nothing to do") {
			t.Errorf("%q: %d signals\n%s", args, f.signals, e.out)
		}
	}
}

func TestSignals(t *testing.T) {
	closed := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		case <-time.After(20 * time.Millisecond):
			return false
		}
	}
	for _, tc := range []struct {
		name           string
		up             bool
		sigs           []os.Signal
		drain, stopped bool
	}{
		{"ctrl-c drains", true, []os.Signal{os.Interrupt}, true, false},
		{"second ctrl-c stops", true, []os.Signal{os.Interrupt, os.Interrupt}, true, true},
		{"usr1 drains", true, []os.Signal{syscall.SIGUSR1, syscall.SIGUSR1}, true, false},
		{"usr1 then ctrl-c stops", true, []os.Signal{syscall.SIGUSR1, os.Interrupt}, true, true},
		{"term stops", true, []os.Signal{syscall.SIGTERM}, false, true},
		{"other command, ctrl-c", false, []os.Signal{os.Interrupt}, false, true},
		{"other command, usr1", false, []os.Signal{syscall.SIGUSR1}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{}
			d := &drain{started: make(chan struct{}), path: filepath.Join(t.TempDir(), "x.drain"), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if tc.up {
				a.drain.Store(d)
			}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			sigs := make(chan os.Signal, len(tc.sigs))
			for _, s := range tc.sigs {
				sigs <- s
			}
			close(sigs)
			a.handleSignals(sigs, stop)
			if closed(d.started) != tc.drain || closed(ctx.Done()) != tc.stopped {
				t.Errorf("drain %v, stopped %v", closed(d.started), closed(ctx.Done()))
			}
			if s, _ := readDrain(d.path, os.Getpid()); (s == drainRunning) != tc.drain {
				t.Errorf("recorded state %q", s)
			}
		})
	}
}

func TestDrainFinish(t *testing.T) {
	newDrain := func() *drain {
		return &drain{started: make(chan struct{}), path: filepath.Join(t.TempDir(), "x.drain"), log: slog.New(slog.NewTextHandler(io.Discard, nil)), hold: time.Hour}
	}
	// Ctrl-C: exits without waiting for anyone.
	d := newDrain()
	d.begin(false)
	d.finish(context.Background())

	// SIGUSR1: says it has drained, then waits for the stop.
	d = newDrain()
	d.begin(true)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.finish(ctx); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if s, _ := readDrain(d.path, os.Getpid()); s == drainDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never reported drained")
		}
	}
	stop()
	<-done

	// Nobody stops it: it exits by itself.
	d = newDrain()
	d.hold = time.Millisecond
	d.begin(true)
	d.finish(context.Background())
}
