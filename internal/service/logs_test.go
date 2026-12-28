package service

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptCmd answers each Attach with the next output.
type scriptCmd struct {
	fakeCmd
	outputs []string
}

func (s *scriptCmd) Attach(ctx context.Context, out, errOut io.Writer, name string, args ...string) error {
	if len(s.outputs) > 0 {
		io.WriteString(out, s.outputs[0])
		s.outputs = s.outputs[1:]
	}
	return s.fakeCmd.Attach(ctx, out, errOut, name, args...)
}

func installed(t *testing.T, kind string) *Manager {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", "")
	m := &Manager{Spec: spec(kind, t.TempDir()), Account: "a"}
	if err := os.MkdirAll(filepath.Dir(m.Spec.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Spec.Path(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLogsMatchJournal(t *testing.T) {
	m := installed(t, KindSystemdUser)
	f := &scriptCmd{outputs: []string{"a 1\nb 1\na 2\na 3\nb 2\n-- cursor: s=abc;i=5\n", "b 3\na 4\n"}}
	m.Cmd = f
	var out strings.Builder
	match := func(l string) bool { return strings.HasPrefix(l, "a ") }
	if err := m.Logs(context.Background(), &out, io.Discard, LogOptions{Lines: 2, Follow: true, Match: match}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "a 2\na 3\na 4\n" {
		t.Errorf("output %q", out.String())
	}
	want := "journalctl --user --unit ghsr.service --no-pager --lines all --show-cursor\n" +
		"journalctl --user --unit ghsr.service --no-pager --follow --no-tail --after-cursor s=abc;i=5"
	if got := strings.Join(f.calls, "\n"); got != want {
		t.Errorf("calls:\n%s", got)
	}
}

type lockedBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuilder) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The real tail, which CI runs in both its GNU and BSD versions.
func TestLogsMatchFile(t *testing.T) {
	if _, err := exec.LookPath("tail"); err != nil {
		t.Skip(err)
	}
	m := installed(t, KindLaunchd)
	m.Cmd = Exec{}
	path := m.Spec.LogFile()
	os.MkdirAll(filepath.Dir(path), 0o755)
	// The last line is still being written.
	os.WriteFile(path, []byte("a 1\nb 1\na 2\na 3\na unfin"), 0o600)
	match := func(l string) bool { return strings.HasPrefix(l, "a ") }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &lockedBuilder{}
	done := make(chan error, 1)
	go func() {
		done <- m.Logs(ctx, out, io.Discard, LogOptions{Lines: 2, Follow: true, Match: match})
	}()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for deadline := time.Now().Add(10 * time.Second); out.String() != "a 2\na 3\n"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("recent lines: %q", out.String())
		}
	}
	fmt.Fprint(f, "ished\nb 2\na 4\n")
	want := "a 2\na 3\na unfinished\na 4\n"
	for deadline := time.Now().Add(10 * time.Second); out.String() != want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("output %q, want %q", out.String(), want)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
