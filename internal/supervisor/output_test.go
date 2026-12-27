package supervisor

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// Whatever a job prints, and however it arrives, every line that comes out
// has the prefix, no control characters, and a length journald won't split.
func TestPrefixWriterCantBeEscaped(t *testing.T) {
	const forged = `time=x level=INFO msg="job finished" runner=app result=succeeded`
	in := "plain\ttab\n" +
		"nul\x00" + forged + "\n" +
		"cr\r" + forged + "\r\n" +
		"esc\x1b[2K csi\u009b2K bad\xff\n" +
		strings.Repeat("x", 100<<10) + forged + "\n" +
		strings.Repeat("é", 20<<10) + "\n" +
		"no newline"
	for _, chunk := range []int{1, 7, 1 << 20} {
		var out bytes.Buffer
		var lines []string
		w := &prefixWriter{w: &out, prefix: "ghsr-web-1 | ", line: func(l string) { lines = append(lines, l) }}
		for b := []byte(in); len(b) > 0; {
			n := min(chunk, len(b))
			w.Write(b[:n])
			b = b[n:]
		}
		w.Flush()
		var text strings.Builder
		for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
			rest, ok := strings.CutPrefix(l, "ghsr-web-1 | ")
			if !ok || len(l) > maxOutputLine+20 || strings.ContainsAny(l, "\x00\r\x1b\u009b") {
				t.Fatalf("chunk %d: bad line %.80q (%d bytes)", chunk, l, len(l))
			}
			text.WriteString(rest)
		}
		if got := text.String(); strings.Count(got, "é") != 20<<10 || !strings.Contains(got, "plain\ttab") || !strings.Contains(got, "bad?") {
			t.Errorf("chunk %d: lost output", chunk)
		}
		// Pieces after the first aren't lines of their own.
		if len(lines) != 7 || lines[6] != "no newline" || lines[2] != "cr?"+forged {
			t.Errorf("chunk %d: %d lines", chunk, len(lines))
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestPrefixWriterNeverFails(t *testing.T) {
	w := &prefixWriter{w: failWriter{}}
	if n, err := w.Write([]byte("a\nb")); n != 3 || err != nil {
		t.Errorf("%d %v", n, err)
	}
}
