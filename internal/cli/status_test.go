package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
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
`))
	if err != nil {
		t.Fatal(err)
	}
	c.APIURL = srv.URL
	bin := filepath.Join(t.TempDir(), "docker") // no containers at all
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &app{out: &out, errOut: &out, docker: &docker.CLI{Bin: bin}}
	rep, err := a.status(context.Background(), statusQuery{config: c, now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.printStatus(rep, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`pool open: not serving: octo/open is public`,
		`pool closed: no runners, but nothing on GitHub blocks it`,
		`pool unknown: not serving: checking octo/unknown`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	// The same, for --json.
	for i, want := range []string{poolBlocked, poolDown, poolBlocked} {
		if p := rep.Pools[i]; p.State != want || p.Reason == "" {
			t.Errorf("%+v, want %s", p, want)
		}
	}

	// While draining, pools are expected to run out of runners.
	out.Reset()
	rep, err = a.status(context.Background(), statusQuery{config: c, now: time.Now(), draining: true})
	if err != nil {
		t.Fatal(err)
	}
	a.printStatus(rep, false)
	if !strings.Contains(out.String(), "draining: taking no new jobs; 0 job(s) left") || strings.Contains(out.String(), "pool ") || rep.Pools[0].State != poolDraining {
		t.Errorf("draining:\n%s", out.String())
	}

	// GitHub not asked.
	rep, err = a.status(context.Background(), statusQuery{config: c, now: time.Now(), noGitHub: "because"})
	if err != nil || rep.Pools[0].State != poolUnknown || len(rep.Notes) != 1 {
		t.Errorf("%v %+v", err, rep)
	}
}
