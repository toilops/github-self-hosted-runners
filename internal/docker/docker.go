// Package docker drives the docker CLI. Shelling out (rather than linking
// the Engine SDK) means ghsr follows whatever the user's `docker` already
// talks to: Docker Engine, Docker Desktop, OrbStack, Colima or Podman's
// docker-compatible CLI, including the active `docker context`.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Labels ghsr puts on everything it creates.
const (
	LabelManaged  = "dev.ghsr.managed"
	LabelRunner   = "dev.ghsr.runner"
	LabelRunnerID = "dev.ghsr.runner-id"
	LabelScope    = "dev.ghsr.scope"
)

// CLI runs docker commands.
type CLI struct {
	// Bin is the docker binary. Default "docker" ($GHSR_DOCKER overrides).
	Bin string
}

// New returns a CLI using $GHSR_DOCKER or "docker".
func New() *CLI {
	bin := os.Getenv("GHSR_DOCKER")
	if bin == "" {
		bin = "docker"
	}
	return &CLI{Bin: bin}
}

func (d *CLI) output(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("docker %s: %s", args[0], msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Info is what ghsr needs to know about the daemon.
type Info struct {
	ServerVersion   string `json:"ServerVersion"`
	OperatingSystem string `json:"OperatingSystem"`
	OSType          string `json:"OSType"`
	Architecture    string `json:"Architecture"`
	SecurityOptions []string
}

// Rootless reports whether the daemon runs rootless.
func (i Info) Rootless() bool {
	for _, o := range i.SecurityOptions {
		if strings.Contains(o, "rootless") {
			return true
		}
	}
	return false
}

// Desktop reports whether the daemon runs in a VM (Docker Desktop, OrbStack,
// Colima...) rather than on this host's kernel, so host iptables rules don't
// reach its containers.
func (i Info) Desktop() bool {
	os := strings.ToLower(i.OperatingSystem)
	return strings.Contains(os, "docker desktop") || strings.Contains(os, "orbstack") ||
		strings.Contains(os, "colima") || strings.Contains(os, "boot2docker")
}

// RunnerArch maps the daemon architecture to the runner's label (x64, arm64).
func (i Info) RunnerArch() (string, error) {
	switch i.Architecture {
	case "x86_64", "amd64":
		return "x64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("unsupported Docker architecture %q (need x86_64 or aarch64)", i.Architecture)
}

// Info queries the daemon.
func (d *CLI) Info(ctx context.Context) (Info, error) {
	out, err := d.output(ctx, "info", "--format", "{{json .}}")
	if err != nil {
		return Info{}, fmt.Errorf("is Docker running? %w", err)
	}
	var i Info
	if err := json.Unmarshal([]byte(out), &i); err != nil {
		return Info{}, fmt.Errorf("docker info: %w", err)
	}
	if i.OSType != "" && i.OSType != "linux" {
		return i, fmt.Errorf("Docker is running %s containers; switch it to Linux containers", i.OSType)
	}
	return i, nil
}

// EnsureNetwork creates a bridge network (if missing) where containers
// can't talk to each other, and returns its IPv4 subnet.
func (d *CLI) EnsureNetwork(ctx context.Context, name, runner string) (string, error) {
	if _, err := d.output(ctx, "network", "inspect", name); err != nil {
		if _, err := d.output(ctx, "network", "create", "--driver", "bridge",
			"--label", LabelManaged+"=true", "--label", LabelRunner+"="+runner,
			"--opt", "com.docker.network.bridge.enable_icc=false",
			name); err != nil {
			return "", err
		}
	}
	out, err := d.output(ctx, "network", "inspect", name, "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}")
	if err != nil {
		return "", err
	}
	for _, s := range strings.Fields(out) {
		if !strings.Contains(s, ":") {
			return s, nil
		}
	}
	return "", fmt.Errorf("network %s has no IPv4 subnet", name)
}

// RemoveNetwork removes a network, ignoring one that is already gone.
func (d *CLI) RemoveNetwork(ctx context.Context, name string) error {
	_, err := d.output(ctx, "network", "rm", name)
	if err != nil && strings.Contains(err.Error(), "not found") {
		return nil
	}
	return err
}

// RunSpec describes one job container.
type RunSpec struct {
	Name    string
	Image   string
	Network string
	Labels  map[string]string
	// Env is passed by name only (-e KEY) with values in the docker CLI's
	// environment, so secrets never appear in a process command line.
	Env       map[string]string
	CPUs      string
	Memory    string
	TmpSize   string
	PidsLimit int
}

// Args returns the `docker run` arguments for a hardened, throwaway job
// container.
func (s RunSpec) Args() []string {
	args := []string{"run", "--rm", "--init", "--sig-proxy=false",
		"--name", s.Name,
		"--network", s.Network,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges=true",
		"--pids-limit", fmt.Sprint(s.PidsLimit),
		"--cpus", s.CPUs,
		"--memory", s.Memory,
		// exec: yarn 3 and others run scripts from shims in /tmp.
		"--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=" + s.TmpSize + ",mode=1777",
		"--log-driver", "json-file", "--log-opt", "max-size=10m", "--log-opt", "max-file=3",
		"--stop-timeout", "60",
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	for _, k := range sortedKeys(s.Env) {
		args = append(args, "-e", k)
	}
	return append(args, s.Image)
}

// Run starts a job container and waits for it to exit, copying its output
// to out line by line. When ctx is cancelled it stops the container (giving
// the runner 60 s to cancel its job) and waits for it.
func (d *CLI) Run(ctx context.Context, s RunSpec, out io.Writer) (int, error) {
	cmd := exec.Command(d.Bin, s.Args()...)
	// Own process group: a Ctrl-C in the terminal goes to ghsr, which stops
	// the container gracefully, not straight to the docker CLI.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = os.Environ()
	for _, k := range sortedKeys(s.Env) {
		cmd.Env = append(cmd.Env, k+"="+s.Env[k])
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			fmt.Fprintln(out, sc.Text())
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	if err := cmd.Start(); err != nil {
		pw.Close()
		<-copied
		return -1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		stopCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		_, _ = d.output(stopCtx, "stop", "--time", "60", s.Name)
		cancel()
		err = <-done
	}
	pw.Close()
	<-copied
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// Container is a ghsr-managed container.
type Container struct {
	Name   string
	Image  string
	Status string
	Labels map[string]string
}

// ListManaged lists running ghsr containers.
func (d *CLI) ListManaged(ctx context.Context) ([]Container, error) {
	out, err := d.output(ctx, "ps", "--filter", "label="+LabelManaged+"=true", "--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	var cs []Container
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var raw struct {
			Names, Image, Status, Labels string
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, fmt.Errorf("docker ps: %w", err)
		}
		c := Container{Name: raw.Names, Image: raw.Image, Status: raw.Status, Labels: map[string]string{}}
		for _, kv := range strings.Split(raw.Labels, ",") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				c.Labels[k] = v
			}
		}
		cs = append(cs, c)
	}
	return cs, nil
}

// Stop stops a container, giving it time to cancel its job.
func (d *CLI) Stop(ctx context.Context, name string) error {
	_, err := d.output(ctx, "stop", "--time", "60", name)
	return err
}

// RemoveForce removes a container if it exists (left over from a crash).
func (d *CLI) RemoveForce(ctx context.Context, name string) {
	_, _ = d.output(ctx, "rm", "--force", name)
}

// ImageLabels returns an image's labels, or ok=false if it doesn't exist.
func (d *CLI) ImageLabels(ctx context.Context, ref string) (map[string]string, bool, error) {
	out, err := d.output(ctx, "image", "inspect", ref, "--format", "{{json .Config.Labels}}")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such image") {
			return nil, false, nil
		}
		return nil, false, err
	}
	labels := map[string]string{}
	if out != "null" {
		if err := json.Unmarshal([]byte(out), &labels); err != nil {
			return nil, false, err
		}
	}
	return labels, true, nil
}

// Build builds an image from a tar build context on stdin.
func (d *CLI) Build(ctx context.Context, tag string, buildArgs, labels map[string]string, contextTar io.Reader, out io.Writer) error {
	args := []string{"build", "--pull", "--tag", tag}
	for _, k := range sortedKeys(buildArgs) {
		args = append(args, "--build-arg", k+"="+buildArgs[k])
	}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	args = append(args, "-")
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = contextTar, out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build %s: %w", tag, err)
	}
	return nil
}

// BuildDir builds an image from a directory context and Dockerfile.
func (d *CLI) BuildDir(ctx context.Context, tag, dir, dockerfile string, buildArgs, labels map[string]string, out io.Writer) error {
	args := []string{"build", "--tag", tag, "--file", dockerfile}
	for _, k := range sortedKeys(buildArgs) {
		args = append(args, "--build-arg", k+"="+buildArgs[k])
	}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	args = append(args, dir)
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build %s: %w", tag, err)
	}
	return nil
}

// Tag points target at source.
func (d *CLI) Tag(ctx context.Context, source, target string) error {
	_, err := d.output(ctx, "tag", source, target)
	return err
}

// Images lists image references (repo:tag) in a repository.
func (d *CLI) Images(ctx context.Context, repo string) ([]string, error) {
	out, err := d.output(ctx, "image", "ls", repo, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// RemoveImage removes an image tag. Images in use by a container stay.
func (d *CLI) RemoveImage(ctx context.Context, ref string) error {
	_, err := d.output(ctx, "image", "rm", ref)
	return err
}

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }
