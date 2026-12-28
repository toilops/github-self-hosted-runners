package supervisor

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// maxOutputLine is the longest piece of job output written as one line.
// journald starts a new record after 48 KB by default.
const maxOutputLine = 16 << 10

// prefixWriter writes a runner's output with every line prefixed, so that
// it can be told apart from ghsr's own log lines and other runners' output.
// A job can write anything here, so nothing it writes may end up without
// the prefix: long lines are split into prefixed pieces, and control
// characters are replaced (journald ends a record at a NUL; a carriage
// return or an escape sequence rewrites a terminal).
//
// It never fails: a job must not stop because its output can't be logged.
type prefixWriter struct {
	mu     sync.Mutex
	w      io.Writer
	prefix string
	// line, if set, gets the start of each line, cleaned but not prefixed.
	line func(string)
	buf  []byte
	mid  bool // buf continues a line whose start was already written
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		switch {
		case i > maxOutputLine, i < 0 && len(p.buf) > maxOutputLine:
			cut := maxOutputLine
			for n := 1; n < utf8.UTFMax && !utf8.RuneStart(p.buf[cut]); n++ {
				cut--
			}
			p.emit(p.buf[:cut], false)
			p.buf = p.buf[cut:]
		case i < 0:
			return len(b), nil
		default:
			p.emit(p.buf[:i], true)
			p.buf = p.buf[i+1:]
		}
	}
}

func (p *prefixWriter) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.buf) > 0 {
		p.emit(p.buf, true)
		p.buf = nil
	}
}

// emit writes one piece of a line; end says whether the line ends with it.
func (p *prefixWriter) emit(b []byte, end bool) {
	s := string(b)
	if end {
		s = strings.TrimSuffix(s, "\r")
	}
	s = printable(s)
	_, _ = fmt.Fprintf(p.w, "%s%s\n", p.prefix, s)
	if p.line != nil && !p.mid {
		p.line(s)
	}
	p.mid = !end
}

// printable replaces control characters other than tab, and invalid UTF-8.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}
