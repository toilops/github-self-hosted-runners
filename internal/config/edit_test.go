package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

const editAuth = "auth: {token: {env: T}}   # the token\n\n"

var newPool = Runner{Name: "api", Repository: "you/api", Labels: []string{"api", "on"}, Count: 2}

func TestAddRunner(t *testing.T) {
	const pool = "- name: api\n  repository: you/api\n  labels: [api, \"on\"]\n  count: 2\n"
	indented := "  " + strings.ReplaceAll(strings.TrimSuffix(pool, "\n"), "\n", "\n  ") + "\n"
	for name, tc := range map[string]struct{ before, add, after string }{
		"end of file":         {"runners:\n  - name: app   # mine\n    repository: you/app\n    labels: [app]\n", indented, ""},
		"no trailing newline": {"runners:\n  - {name: app, repository: you/app, labels: [app]}", "\n" + indented, ""},
		"unindented list":     {"runners:\n- name: app\n  repository: you/app\n  labels:\n  - app\n", pool, "\n# Later.\nimage:\n  auto_update: weekly\n"},
		"blank between pools": {"runners:\n  - {name: app, repository: you/app, labels: [app]}\n\n  # Second.\n  - {name: b, repository: you/b, labels: [b]}\n", "\n" + indented, ""},
		"comments after the last pool": {
			"runners:\n  -\n    name: app\n    repository: you/app\n    labels: [app]\n    # allow_public: false\n", indented,
			"\n  # - name: old\n  #   repository: you/old\n\nnetwork:\n    firewall:   true\n",
		},
		"CRLF":         {"runners:\r\n- {name: app, repository: you/app, labels: [app]}\r\n", strings.ReplaceAll(pool, "\n", "\r\n"), "image: {auto_update: weekly}\r\n"},
		"document end": {"runners:\n- {name: app, repository: you/app, labels: [app]}\n", pool, "...\n"},
	} {
		t.Run(name, func(t *testing.T) {
			editAuth := editAuth
			if name == "CRLF" {
				editAuth = strings.ReplaceAll(editAuth, "\n", "\r\n")
			}
			got, err := AddRunner([]byte(editAuth+tc.before+tc.after), newPool)
			if err != nil {
				t.Fatal(err)
			}
			if want := editAuth + tc.before + tc.add + tc.after; string(got) != want {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestAddRunnerRefuses(t *testing.T) {
	flow := editAuth + "runners: [{name: app, repository: you/app, labels: [app]}]\n"
	if _, err := AddRunner([]byte(flow), newPool); !errors.Is(err, ErrLayout) {
		t.Errorf("flow list: %v", err)
	}
	block := editAuth + "runners:\n  - {name: app, repository: you/app, labels: [app]}\n"
	bad := newPool
	bad.Labels = []string{"not a label"}
	if _, err := AddRunner([]byte(block), bad); err == nil || errors.Is(err, ErrLayout) {
		t.Errorf("invalid pool: %v", err)
	}
}

func TestRemoveRunner(t *testing.T) {
	const (
		first  = "  # First.\n  - name: a\n    repository: o/a\n    labels: [a]\n    # allow_public: false\n"
		second = "  # Second,\n  # two lines.\n  - name: b\n    repository: o/b\n    # Interior.\n    labels:\n      - b\n"
		third  = "  - {name: c, repository: o/c, labels: [c]}\n"
		tail   = "\n# Net.\nnetwork: {firewall: true}\n"
	)
	head := editAuth + "runners:\n"
	for name, tc := range map[string]struct{ before, pool, removed, after string }{
		// The comment above the first pool may be about the whole list.
		"first":             {head + first + "\n" + second + tail, "a", strings.TrimPrefix(first, "  # First.\n"), head + "  # First.\n\n" + second + tail},
		"first, no comment": {head + third + "\n" + second, "c", third, head + second},
		"middle":            {head + first + "\n" + second + "\n" + third + tail, "b", second, head + first + "\n" + third + tail},
		"last":              {head + first + "\n" + second + tail, "b", second, head + first + tail},
		"last in file":      {head + first + "\n" + second, "b", second, head + first},
		"no blanks":         {head + first + second + third, "b", second, head + first + third},
	} {
		t.Run(name, func(t *testing.T) {
			out, removed, err := RemoveRunner([]byte(tc.before), tc.pool)
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.after {
				t.Errorf("got:\n%s\nwant:\n%s", out, tc.after)
			}
			if string(removed) != tc.removed {
				t.Errorf("removed:\n%s", removed)
			}
		})
	}
}

func TestRemoveRunnerRefuses(t *testing.T) {
	one := editAuth + "runners:\n  - {name: a, repository: o/a, labels: [a]}\n"
	anchored := editAuth + "runners:\n  - {name: a, repository: o/a, labels: [a], resources: &r {cpus: 4}}\n  - {name: b, repository: o/b, labels: [b], resources: *r}\n"
	for name, tc := range map[string]struct{ data, pool string }{
		"unknown":       {anchored, "nope"},
		"only":          {one, "a"},
		"anchor in use": {anchored, "a"},
	} {
		if out, _, err := RemoveRunner([]byte(tc.data), tc.pool); err == nil {
			t.Errorf("%s: want an error, got\n%s", name, out)
		}
	}
}

// Adding a pool to the documented example and removing it again gives back
// the same file.
func TestEditExampleRoundTrip(t *testing.T) {
	data, err := os.ReadFile("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	added, err := AddRunner(data, newPool)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(added), string(data)) {
		t.Error("adding changed the existing text")
	}
	back, _, err := RemoveRunner(added, "api")
	if err != nil {
		t.Fatal(err)
	}
	if string(back) != string(data) {
		t.Errorf("round trip changed the file:\n%s", back)
	}
}
