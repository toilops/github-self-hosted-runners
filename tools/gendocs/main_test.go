package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
)

func TestGenerate(t *testing.T) {
	// Any default taken from the environment would show this path.
	fake := filepath.Join(t.TempDir(), "gendocs-fake-home")
	t.Setenv("HOME", fake)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(fake, "xdg"))
	t.Setenv("GHSR_CONFIG", filepath.Join(fake, "ghsr.yaml"))

	out := filepath.Join(t.TempDir(), "cli")
	if err := run(out, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"index.md", "ghsr.md", "ghsr_up.md", "ghsr_service_install.md", "ghsr_secret_import.md"} {
		if _, err := os.Stat(filepath.Join(out, want)); err != nil {
			t.Errorf("missing %s", want)
		}
	}
	idx, _ := os.ReadFile(filepath.Join(out, "index.md"))
	if !strings.Contains(string(idx), "v1.2.3") {
		t.Error("index doesn't name the version")
	}

	link := regexp.MustCompile(`\]\(([^)#]+\.md)\)`)
	pages, _ := filepath.Glob(filepath.Join(out, "*.md"))
	for _, p := range pages {
		b, _ := os.ReadFile(p)
		s := string(b)
		for _, m := range link.FindAllStringSubmatch(s, -1) {
			if _, err := os.Stat(filepath.Join(out, m[1])); err != nil {
				t.Errorf("%s links to missing %s", filepath.Base(p), m[1])
			}
		}
		// Defaults must not depend on the machine or user gendocs ran on.
		if strings.Contains(s, fake) {
			t.Errorf("%s shows a default taken from the environment (%s)", filepath.Base(p), fake)
		}
		if !strings.HasPrefix(s, "---\nedit_url: ") {
			t.Errorf("%s doesn't start with the edit_url front matter", filepath.Base(p))
		}
		if strings.Contains(s, "| `"+config.DefaultPath()+"` |") || strings.Contains(s, "| `"+secret.DefaultStore()+"` |") {
			t.Errorf("%s shows a default that depends on where gendocs ran", filepath.Base(p))
		}
	}
}

// Go code (unit files, starter configs, messages) must link to the docs
// site, not to README anchors, which move when the README is edited.
func TestNoReadmeAnchorLinks(t *testing.T) {
	bad := regexp.MustCompile(`github\.com/toilops/github-self-hosted-runners(/blob/[^/]+/README\.md)?#`)
	err := filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "site" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := bad.Find(b); m != nil {
			t.Errorf("%s links to a README anchor (%s); link to https://toilops.github.io/github-self-hosted-runners/ instead", path, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
