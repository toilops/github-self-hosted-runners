package docker

import (
	"slices"
	"strings"
	"testing"
)

func TestRunArgsHardenedAndSecretFree(t *testing.T) {
	s := RunSpec{
		Name: "ghsr-ui-1", Image: "ghsr/runner:current", Network: "ghsr-ui",
		Labels: map[string]string{LabelRunner: "ui"},
		Env:    map[string]string{"GHSR_JIT_CONFIG": "s3cret"},
		CPUs:   "2", Memory: "4g", TmpSize: "2g", PidsLimit: 2048,
	}
	args := s.Args()
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "s3cret") {
		t.Fatal("secret value in docker command line")
	}
	for _, want := range []string{"--rm", "--init", "--cap-drop ALL", "--security-opt no-new-privileges=true",
		"--network ghsr-ui", "-e GHSR_JIT_CONFIG", "--pids-limit 2048", "--memory 4g"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	for _, bad := range []string{"--privileged", "--cap-add", "-v", "--volume", "docker.sock"} {
		if slices.Contains(args, bad) || strings.Contains(joined, "docker.sock") {
			t.Errorf("unexpected %q in %s", bad, joined)
		}
	}
	if args[len(args)-1] != "ghsr/runner:current" {
		t.Errorf("image must be last: %v", args)
	}
}

func TestInfo(t *testing.T) {
	for arch, want := range map[string]string{"x86_64": "x64", "aarch64": "arm64", "arm64": "arm64"} {
		if got, err := (Info{Architecture: arch}).RunnerArch(); err != nil || got != want {
			t.Errorf("%s: %q %v", arch, got, err)
		}
	}
	if _, err := (Info{Architecture: "s390x"}).RunnerArch(); err == nil {
		t.Error("s390x should be unsupported")
	}
	if !(Info{OperatingSystem: "Docker Desktop"}).Desktop() || (Info{OperatingSystem: "Ubuntu 24.04.1 LTS"}).Desktop() {
		t.Error("Desktop detection")
	}
	if !(Info{SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless"}}).Rootless() {
		t.Error("Rootless detection")
	}
}
