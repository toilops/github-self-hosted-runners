package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// LogOptions select what Logs prints.
type LogOptions struct {
	Lines  int  // recent lines to print
	Follow bool // keep printing new ones until ctx is done
	// Match, if set, picks the lines to print. Lines then counts matching
	// lines.
	Match func(line string) bool
}

// Logs prints the service's output.
func (m *Manager) Logs(ctx context.Context, out, errOut io.Writer, o LogOptions) error {
	if err := m.mustBeInstalled(); err != nil {
		return err
	}
	var err error
	switch {
	case m.Spec.Kind == KindLaunchd:
		if _, serr := os.Stat(m.Spec.LogFile()); errors.Is(serr, os.ErrNotExist) && !o.Follow {
			fmt.Fprintf(errOut, "no log yet at %s\n", m.Spec.LogFile())
			return nil
		}
		if o.Match != nil {
			err = m.filterFile(ctx, out, errOut, o)
			break
		}
		args := []string{"-n", strconv.Itoa(o.Lines)}
		if o.Follow {
			args = append(args, "-F")
		}
		err = m.Cmd.Attach(ctx, out, errOut, "tail", append(args, m.Spec.LogFile())...)
	case o.Match != nil:
		err = m.filterJournal(ctx, out, errOut, o)
	default:
		args := append(m.journalArgs(), "--lines", strconv.Itoa(o.Lines), "--no-pager")
		if o.Follow {
			args = append(args, "--follow")
		}
		err = m.Cmd.Attach(ctx, out, errOut, "journalctl", args...)
	}
	if ctx.Err() != nil {
		return nil // Ctrl-C while following
	}
	return err
}

func (m *Manager) journalArgs() []string {
	var args []string
	if m.Spec.Kind == KindSystemdUser {
		args = append(args, "--user")
	}
	return append(args, "--unit", m.Spec.Unit())
}

// cursorPrefix starts the line journalctl --show-cursor ends with.
const cursorPrefix = "-- cursor: "

// filterJournal reads the unit's whole journal for the last matching lines,
// then follows from the exact entry where that stopped.
func (m *Manager) filterJournal(ctx context.Context, out, errOut io.Writer, o LogOptions) error {
	recent := tail{max: o.Lines}
	cursor := ""
	w := &lineWriter{line: func(l string) error {
		if c, ok := strings.CutPrefix(l, cursorPrefix); ok {
			cursor = c
		} else if o.Match(l) {
			recent.add(l)
		}
		return nil
	}}
	args := append(m.journalArgs(), "--no-pager", "--lines", "all", "--show-cursor")
	if err := m.Cmd.Attach(ctx, w, errOut, "journalctl", args...); err != nil {
		return err
	}
	if err := recent.print(out); err != nil || !o.Follow {
		return err
	}
	args = append(m.journalArgs(), "--no-pager", "--follow", "--no-tail")
	if cursor != "" {
		args = append(args, "--after-cursor", cursor)
	}
	return m.Cmd.Attach(ctx, matching(out, o.Match), errOut, "journalctl", args...)
}

// filterFile is filterJournal for the log file ghsr writes on macOS.
func (m *Manager) filterFile(ctx context.Context, out, errOut io.Writer, o LogOptions) error {
	recent := tail{max: o.Lines}
	var read int64 // bytes of complete lines
	f, err := os.Open(m.Spec.LogFile())
	if err != nil && !(o.Follow && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if err == nil {
		defer f.Close()
		r := bufio.NewReader(f)
		for {
			l, err := r.ReadString('\n')
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			read += int64(len(l))
			if l = strings.TrimSuffix(l, "\n"); o.Match(l) {
				recent.add(l)
			}
		}
	}
	if err := recent.print(out); err != nil || !o.Follow {
		return err
	}
	return m.Cmd.Attach(ctx, matching(out, o.Match), errOut, "tail", "-c", fmt.Sprintf("+%d", read+1), "-F", m.Spec.LogFile())
}

// matching passes on the lines that match.
func matching(out io.Writer, match func(string) bool) io.Writer {
	return &lineWriter{line: func(l string) error {
		if !match(l) {
			return nil
		}
		_, err := fmt.Fprintln(out, l)
		return err
	}}
}

// lineWriter calls line with each complete line written to it.
type lineWriter struct {
	line func(string) error
	buf  []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		l := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if err := w.line(l); err != nil {
			return 0, err
		}
	}
}

// tail keeps the last max lines added.
type tail struct {
	max   int
	lines []string
}

func (t *tail) add(l string) {
	if t.max <= 0 {
		return
	}
	if len(t.lines) == t.max {
		t.lines = t.lines[1:]
	}
	t.lines = append(t.lines, l)
}

func (t *tail) print(out io.Writer) error {
	for _, l := range t.lines {
		if _, err := fmt.Fprintln(out, l); err != nil {
			return err
		}
	}
	return nil
}
