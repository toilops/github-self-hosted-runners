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
		if strings.Contains(s, "| `"+config.DefaultPath()+"` |") || strings.Contains(s, "| `"+secret.DefaultStore()+"` |") {
			t.Errorf("%s shows a default that depends on where gendocs ran", filepath.Base(p))
		}
	}
}
