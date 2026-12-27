package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/toilops/github-self-hosted-runners/internal/config"
)

func TestStatusExplainsIdlePools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runners"):
			io.WriteString(w, `{"total_count": 0, "runners": []}`)
		case r.URL.Path == "/repos/octo/open":
			io.WriteString(w, `{"private": false, "visibility": "public"}`)
		case r.URL.Path == "/repos/octo/closed":
			io.WriteString(w, `{"private": true, "visibility": "private"}`)
		default:
			http.Error(w, `{"message": "Bad gateway"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("GHSR_TEST_TOKEN", "x")
	c, err := config.Parse([]byte(`
auth: {token: {env: GHSR_TEST_TOKEN}}
runners:
  - {name: open, repository: octo/open, labels: [a]}
  - {name: closed, repository: octo/closed, labels: [b]}
  - {name: unknown, repository: octo/unknown, labels: [c]}
  - {name: serving, repository: octo/serving, labels: [d]}
`))
	if err != nil {
		t.Fatal(err)
	}
	c.APIURL = srv.URL
	var out bytes.Buffer
	a := &app{out: &out, errOut: &out}
	a.statusIdlePools(context.Background(), c, map[string]bool{"serving": true})
	for _, want := range []string{
		`not serving: runner "open": octo/open is public`,
		`runner "closed": no containers, but nothing on GitHub blocks it`,
		`not serving: runner "unknown": checking octo/unknown`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), `runner "serving"`) {
		t.Errorf("a serving pool was reported:\n%s", out.String())
	}
}
