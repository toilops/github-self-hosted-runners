package docker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRunArgsHardenedAndSecretFree(t *testing.T) {
	s := RunSpec{
		Name: "ghsr-ui-1", Image: "sha256:abc", Network: "container:ghsr-ui-1-net",
		Labels: map[string]string{LabelRunner: "ui"},
		Env:    map[string]string{"GHSR_JIT_CONFIG": "s3cret"},
		CPUs:   "2", Memory: "4g", TmpSize: "2g", PidsLimit: 2048, Disk: "20g",
	}
	args := s.Args()
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "s3cret") {
		t.Fatal("secret value in docker command line")
	}
	for _, want := range []string{"create --rm --init --pull=never", "--cap-drop ALL", "--security-opt no-new-privileges=true",
		"--network container:ghsr-ui-1-net", "-e GHSR_JIT_CONFIG", "--pids-limit 2048", "--memory 4g --memory-swap 4g",
		"--storage-opt size=20g"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	for _, bad := range []string{"--privileged", "--cap-add", "-v", "--volume"} {
		if slices.Contains(args, bad) || strings.Contains(joined, "docker.sock") {
			t.Errorf("unexpected %q in %s", bad, joined)
		}
	}
	if args[len(args)-1] != "sha256:abc" {
		t.Errorf("image must be last: %v", args)
	}
}

func TestRunnerArch(t *testing.T) {
	for arch, want := range map[string]string{"x86_64": "x64", "aarch64": "arm64", "arm64": "arm64"} {
		if got, err := (Info{Architecture: arch}).RunnerArch(); err != nil || got != want {
			t.Errorf("%s: %q %v", arch, got, err)
		}
	}
	if _, err := (Info{Architecture: "s390x"}).RunnerArch(); err == nil {
		t.Error("s390x should be unsupported")
	}
}

// fakeDocker writes a shell script standing in for the docker CLI.
func fakeDocker(t *testing.T, script string) *CLI {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "docker")
	log := filepath.Join(dir, "log")
	body := "#!/bin/sh\necho \"$*\" >> " + log + "\n" + script
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return &CLI{Bin: p}
}

func calls(t *testing.T, d *CLI) string {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(d.Bin), "log"))
	return string(b)
}

func TestRunCancelBeforeStartIsBounded(t *testing.T) {
	// `start --attach` waits forever (an idle runner); `stop` makes it exit.
	d := fakeDocker(t, `case "$1" in
start) trap 'exit 143' TERM; echo started; while [ ! -f "$(dirname "$0")/stopped" ]; do sleep 0.1; done; exit 143 ;;
stop) touch "$(dirname "$0")/stopped" ;;
esac`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start := time.Now()
	res, err := d.Run(ctx, RunSpec{Name: "c", Image: "i", Network: "n", CPUs: "1", Memory: "1g", TmpSize: "1g", PidsLimit: 64}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 143 || time.Since(start) > 10*time.Second {
		t.Errorf("res %+v after %s", res, time.Since(start))
	}
	log := calls(t, d)
	if !strings.Contains(log, "create --rm") || !strings.Contains(log, "start --attach c") || !strings.Contains(log, "stop --time 60 c") {
		t.Errorf("calls:\n%s", log)
	}
}

func TestRunMaxDuration(t *testing.T) {
	d := fakeDocker(t, `case "$1" in
start) while [ ! -f "$(dirname "$0")/stopped" ]; do sleep 0.1; done; exit 143 ;;
stop) touch "$(dirname "$0")/stopped" ;;
esac`)
	res, err := d.Run(context.Background(), RunSpec{Name: "c", Image: "i", Network: "n", CPUs: "1", Memory: "1g", TmpSize: "1g", PidsLimit: 64, MaxDuration: 200 * time.Millisecond}, io.Discard)
	if err != nil || !res.TimedOut {
		t.Fatalf("res %+v err %v", res, err)
	}
}

func TestRunPassesSecretByEnvOnly(t *testing.T) {
	d := fakeDocker(t, `case "$1" in
create) echo "$GHSR_JIT_CONFIG" > "$(dirname "$0")/env" ;;
start) echo hello; exit 0 ;;
esac`)
	var out strings.Builder
	res, err := d.Run(context.Background(), RunSpec{Name: "c", Image: "i", Network: "n", Env: map[string]string{"GHSR_JIT_CONFIG": "s3cret"}, CPUs: "1", Memory: "1g", TmpSize: "1g", PidsLimit: 64}, &out)
	if err != nil || res.ExitCode != 0 || out.String() != "hello\n" {
		t.Fatalf("%+v %v %q", res, err, out.String())
	}
	env, _ := os.ReadFile(filepath.Join(filepath.Dir(d.Bin), "env"))
	if strings.TrimSpace(string(env)) != "s3cret" {
		t.Errorf("env not passed: %q", env)
	}
	if strings.Contains(calls(t, d), "s3cret") {
		t.Error("secret on a command line")
	}
}

func TestInspectNetworkRefusesUnsafe(t *testing.T) {
	for name, tc := range map[string]struct {
		json string
		want string
	}{
		"ok":      {`{"Driver":"bridge","Options":{"com.docker.network.bridge.enable_icc":"false"},"Labels":{"dev.ghsr.managed":"true"},"IPAM":{"Config":[{"Subnet":"172.20.0.0/16","Gateway":"172.20.0.1"}]}}`, ""},
		"foreign": {`{"Driver":"bridge","Options":{"com.docker.network.bridge.enable_icc":"false"},"Labels":{},"IPAM":{"Config":[{"Subnet":"172.20.0.0/16"}]}}`, "wasn't created by ghsr"},
		"icc":     {`{"Driver":"bridge","Options":{},"Labels":{"dev.ghsr.managed":"true"},"IPAM":{"Config":[{"Subnet":"172.20.0.0/16"}]}}`, "no longer has"},
		"ipv6":    {`{"Driver":"bridge","EnableIPv6":true,"Options":{"com.docker.network.bridge.enable_icc":"false"},"Labels":{"dev.ghsr.managed":"true"},"IPAM":{"Config":[{"Subnet":"172.20.0.0/16"}]}}`, "no longer has"},
		"macvlan": {`{"Driver":"macvlan","Options":{"com.docker.network.bridge.enable_icc":"false"},"Labels":{"dev.ghsr.managed":"true"},"IPAM":{"Config":[{"Subnet":"172.20.0.0/16"}]}}`, "no longer has"},
	} {
		t.Run(name, func(t *testing.T) {
			d := fakeDocker(t, `case "$2" in ls) echo abc123 ;; inspect) echo '`+tc.json+`' ;; esac`)
			n, ok, err := d.InspectNetwork(context.Background(), "ghsr-ui")
			if tc.want == "" {
				if err != nil || !ok || n.Subnet != "172.20.0.0/16" || n.Gateway != "172.20.0.1" {
					t.Fatalf("%+v %v %v", n, ok, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLongLineDoesntHideTheRest(t *testing.T) {
	d := fakeDocker(t, `case "$1" in
start|logs) echo first; head -c 2000000 /dev/zero | tr '\0' x; echo; echo last ;;
esac`)
	var lines []string
	if err := d.Logs(context.Background(), "c", func(l string) { lines = append(lines, l) }); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || lines[0] != "first" || !strings.HasPrefix(lines[1], "xxx") || lines[2] != "last" {
		t.Errorf("logs: %d lines", len(lines))
	}
	var out strings.Builder
	if _, err := d.Run(context.Background(), RunSpec{Name: "c", Image: "i", Network: "n"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); len(got) < 2000000 || !strings.HasPrefix(got, "first\n") || !strings.HasSuffix(got, "\nlast\n") {
		t.Errorf("run: %d bytes", len(got))
	}
}
