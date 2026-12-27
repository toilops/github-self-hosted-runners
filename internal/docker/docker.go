// Package docker drives the docker CLI. Shelling out (rather than linking
// the Engine SDK) means ghsr follows whatever the user's `docker` already
// talks to: Docker Engine, Docker Desktop, OrbStack or Colima, including the
// active `docker context`.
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
	LabelManaged    = "dev.ghsr.managed"
	LabelOwner      = "dev.ghsr.owner"       // which ghsr installation (config) started it
	LabelRunner     = "dev.ghsr.runner"      // the pool
	LabelRunnerID   = "dev.ghsr.runner-id"   // GitHub's ID for the runner
	LabelRunnerName = "dev.ghsr.runner-name" // its name on GitHub
	LabelScope      = "dev.ghsr.scope"
	LabelRole       = "dev.ghsr.role" // job, net or docker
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
	return d.outputIn(ctx, nil, args...)
}

func (d *CLI) outputIn(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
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
	CgroupVersion   string
}

// UserNamespaced reports whether the daemon itself runs containers in a user
// namespace (rootless Docker, or userns-remap).
func (i Info) UserNamespaced() bool {
	return slices.ContainsFunc(i.SecurityOptions, func(o string) bool {
		return strings.HasPrefix(o, "name=rootless") || strings.HasPrefix(o, "name=userns")
	})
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
		return i, fmt.Errorf("docker is running %s containers; switch it to Linux containers", i.OSType)
	}
	return i, nil
}

// Network is what ghsr needs to know about a runner network.
type Network struct {
	Subnet  string
	Gateway string
}

// EnsureNetwork returns a runner pool's network, creating it if missing: a
// bridge with inter-container traffic off and no IPv6. An existing network
// is used only if it has exactly those properties and ghsr's label, so a
// network someone else created (or a macvlan) is refused, not trusted.
func (d *CLI) EnsureNetwork(ctx context.Context, name, runner string) (Network, error) {
	n, ok, err := d.InspectNetwork(ctx, name)
	if err != nil {
		return Network{}, err
	}
	if ok {
		return n, nil
	}
	if _, err := d.output(ctx, "network", "create", "--driver", "bridge", "--ipv6=false",
		"--label", LabelManaged+"=true", "--label", LabelRunner+"="+runner,
		"--opt", "com.docker.network.bridge.enable_icc=false",
		name); err != nil {
		return Network{}, err
	}
	n, ok, err = d.InspectNetwork(ctx, name)
	if err == nil && !ok {
		err = fmt.Errorf("network %s vanished after creating it", name)
	}
	return n, err
}

// InspectNetwork returns a ghsr network, ok=false if it doesn't exist, or
// an error if it exists but isn't safe to use.
func (d *CLI) InspectNetwork(ctx context.Context, name string) (Network, bool, error) {
	out, err := d.output(ctx, "network", "ls", "--quiet", "--filter", "name=^"+name+"$")
	if err != nil || out == "" {
		return Network{}, false, err
	}
	out, err = d.output(ctx, "network", "inspect", name, "--format", "{{json .}}")
	if err != nil {
		return Network{}, false, err
	}
	var raw struct {
		Driver     string
		EnableIPv6 bool
		Options    map[string]string
		Labels     map[string]string
		IPAM       struct {
			Config []struct{ Subnet, Gateway string }
		}
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return Network{}, false, fmt.Errorf("docker network inspect %s: %w", name, err)
	}
	switch {
	case raw.Labels[LabelManaged] != "true":
		return Network{}, false, fmt.Errorf("network %s exists but wasn't created by ghsr; remove it or rename the runner", name)
	case raw.Driver != "bridge", raw.EnableIPv6, raw.Options["com.docker.network.bridge.enable_icc"] != "false":
		return Network{}, false, fmt.Errorf("network %s no longer has ghsr's settings (bridge, no IPv6, no inter-container traffic); run ghsr down to recreate it", name)
	}
	for _, c := range raw.IPAM.Config {
		if !strings.Contains(c.Subnet, ":") {
			return Network{Subnet: c.Subnet, Gateway: c.Gateway}, true, nil
		}
	}
	return Network{}, false, fmt.Errorf("network %s has no IPv4 subnet", name)
}

// RemoveNetwork removes a ghsr network, ignoring one that is already gone.
func (d *CLI) RemoveNetwork(ctx context.Context, name string) error {
	out, err := d.output(ctx, "network", "ls", "--quiet", "--filter", "name=^"+name+"$")
	if err != nil || out == "" {
		return err
	}
	_, err = d.output(ctx, "network", "rm", name)
	return err
}

// RunSpec describes one job container.
type RunSpec struct {
	Name  string
	Image string // an image ID; never pulled
	// Network is a network name, or "container:<name>" to join another
	// container's network namespace (the firewall holder).
	Network string
	Labels  map[string]string
	// Env is passed by name only (-e KEY) with values in the docker CLI's
	// environment, so values never appear in a process command line.
	Env       map[string]string
	CPUs      string
	Memory    string
	TmpSize   string
	PidsLimit int
	Disk      string
	// Volumes are named volumes to mount: name -> path. Only jobs with a
	// Docker sidecar have any.
	Volumes map[string]string
	// DockerHost is the job's DOCKER_HOST. Not in Env: that would point the
	// docker CLI ghsr runs at it too.
	DockerHost string
	// MaxDuration stops the container after this long.
	MaxDuration time.Duration
}

// Args returns the `docker create` arguments for a hardened, throwaway job
// container.
func (s RunSpec) Args() []string {
	args := []string{"create", "--rm", "--init",
		// Never fetch: a missing image must fail, not pull a look-alike.
		"--pull=never",
		"--name", s.Name,
		"--network", s.Network,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges=true",
		"--pids-limit", fmt.Sprint(s.PidsLimit),
		"--cpus", s.CPUs,
		"--memory", s.Memory,
		"--memory-swap", s.Memory, // no swap on top of the memory limit
		// exec: yarn 3 and others run scripts from shims in /tmp.
		"--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=" + s.TmpSize + ",mode=1777",
		"--log-driver", "json-file", "--log-opt", "max-size=10m", "--log-opt", "max-file=3",
		"--stop-timeout", "60",
	}
	if s.Disk != "" {
		args = append(args, "--storage-opt", "size="+s.Disk)
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	for _, k := range sortedKeys(s.Env) {
		args = append(args, "-e", k)
	}
	if s.DockerHost != "" {
		args = append(args, "-e", "DOCKER_HOST="+s.DockerHost)
	}
	for _, k := range sortedKeys(s.Volumes) {
		args = append(args, "--volume", k+":"+s.Volumes[k])
	}
	return append(args, s.Image)
}

// Result is how a job container ended.
type Result struct {
	ExitCode int
	TimedOut bool // stopped for exceeding MaxDuration
}

// Run creates a job container, starts it attached and waits for it to
// exit, copying its output to out, whose Write must not fail. Creating first means a cancel always
// has a container to stop. On cancel (or MaxDuration) it stops the
// container, giving the runner 60 s to cancel its job, and waits a bounded
// time before force-removing it.
func (d *CLI) Run(ctx context.Context, s RunSpec, out io.Writer) (Result, error) {
	create := exec.Command(d.Bin, s.Args()...)
	create.Env = append(os.Environ(), envPairs(s.Env)...)
	var stderr bytes.Buffer
	create.Stderr = &stderr
	if err := create.Run(); err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("docker create: %s", strings.TrimSpace(stderr.String()))
	}
	if ctx.Err() != nil {
		d.RemoveForce(context.Background(), s.Name)
		return Result{ExitCode: -1}, nil
	}

	cmd := exec.Command(d.Bin, "start", "--attach", s.Name)
	// Own process group: a Ctrl-C in the terminal goes to ghsr, which stops
	// the container gracefully, not straight to the docker CLI.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The same writer for both, so that os/exec writes to it from one
	// goroutine, which cmd.Wait waits for.
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		d.RemoveForce(context.Background(), s.Name)
		return Result{ExitCode: -1}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var timeout <-chan time.Time
	if s.MaxDuration > 0 {
		t := time.NewTimer(s.MaxDuration)
		defer t.Stop()
		timeout = t.C
	}
	var res Result
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = d.stopAndWait(s.Name, cmd, done)
	case <-timeout:
		res.TimedOut = true
		err = d.stopAndWait(s.Name, cmd, done)
	}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		res.ExitCode = exit.ExitCode()
		return res, nil
	case err != nil:
		res.ExitCode = -1
		return res, err
	}
	return res, nil
}

// stopAndWait stops a container and waits for `docker start --attach` to
// return; if it hasn't 15 s after the stop, it force-removes the container
// and kills the CLI, so shutdown is always bounded.
func (d *CLI) stopAndWait(name string, cmd *exec.Cmd, done <-chan error) error {
	stopCtx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	_, stopErr := d.output(stopCtx, "stop", "--time", "60", name)
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
	}
	d.RemoveForce(context.Background(), name)
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	<-done
	if stopErr != nil {
		return fmt.Errorf("container %s did not stop (%v); removed it", name, stopErr)
	}
	return fmt.Errorf("container %s did not stop; removed it", name)
}

// StartHolder starts a container that only owns a network namespace for
// one job: no capabilities, read-only, IPv6 disabled in the namespace. The
// firewall rules are applied inside it and the job joins it.
func (d *CLI) StartHolder(ctx context.Context, name, image, network string, labels map[string]string) error {
	args := []string{"run", "--detach", "--rm", "--init", "--pull=never",
		"--name", name, "--network", network,
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges=true",
		"--read-only", "--memory", "64m", "--pids-limit", "16",
		"--log-driver", "none",
		"--entrypoint", "sleep",
	}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	sysctls := []string{
		"--sysctl", "net.ipv6.conf.all.disable_ipv6=1",
		"--sysctl", "net.ipv6.conf.default.disable_ipv6=1",
	}
	tail := []string{image, "infinity"}
	_, err := d.output(ctx, slices.Concat(args, sysctls, tail)...)
	if err != nil && strings.Contains(err.Error(), "disable_ipv6") && strings.Contains(err.Error(), "no such file") {
		// The kernel has no IPv6 at all: nothing to disable.
		d.RemoveForce(ctx, name)
		_, err = d.output(ctx, slices.Concat(args, tail)...)
	}
	return err
}

// Exec runs a command in a running container and returns its output.
func (d *CLI) Exec(ctx context.Context, name string, args ...string) (string, error) {
	return d.output(ctx, append([]string{"exec", name}, args...)...)
}

// NetAdmin runs a one-shot command as root with only CAP_NET_ADMIN (and
// NET_RAW, which iptables needs) in another container's network namespace,
// feeding it stdin. It is how firewall rules get into a job's namespace
// without the job ever holding those capabilities.
func (d *CLI) NetAdmin(ctx context.Context, image, netContainer string, stdin []byte, command string, args ...string) (string, error) {
	full := []string{"run", "--rm", "--interactive", "--pull=never",
		"--network", "container:" + netContainer,
		"--user", "0", "--cap-drop", "ALL", "--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW",
		"--security-opt", "no-new-privileges=true", "--log-driver", "none",
		"--entrypoint", command, image}
	return d.outputIn(ctx, bytes.NewReader(stdin), append(full, args...)...)
}

// Container is a ghsr-managed container.
type Container struct {
	Name   string
	Status string
	// Started is when it started; zero if it hasn't yet.
	Started time.Time
	Labels  map[string]string
}

// ListManaged lists ghsr containers (running or not), jobs first: a job
// uses its sidecar's volumes, so it has to be removed before the sidecar.
func (d *CLI) ListManaged(ctx context.Context) ([]Container, error) {
	ids, err := d.output(ctx, "ps", "--all", "--quiet", "--filter", "label="+LabelManaged+"=true")
	if err != nil || ids == "" {
		return nil, err
	}
	out, err := d.output(ctx, append([]string{"inspect", "--format", "{{json .}}"}, strings.Fields(ids)...)...)
	if err != nil {
		return nil, err
	}
	var cs []Container
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var raw struct {
			Name  string
			State struct {
				Status    string
				StartedAt time.Time
			}
			Config struct{ Labels map[string]string }
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, fmt.Errorf("docker inspect: %w", err)
		}
		cs = append(cs, Container{Name: strings.TrimPrefix(raw.Name, "/"), Status: raw.State.Status, Started: raw.State.StartedAt, Labels: raw.Config.Labels})
	}
	rank := func(c Container) int {
		if c.Labels[LabelRole] == "job" {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(cs, func(a, b Container) int { return rank(a) - rank(b) })
	return cs, nil
}

// Logs calls line with each line a container has printed to stdout so far;
// of a very long line, only the start.
func (d *CLI) Logs(ctx context.Context, name string, line func(string)) error {
	cmd := exec.CommandContext(ctx, d.Bin, "logs", name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReaderSize(stdout, 16<<10)
	for rest := false; ; {
		l, more, err := r.ReadLine()
		if err != nil {
			break // the end, or cmd.Wait reports it
		}
		if !rest {
			line(string(l))
		}
		rest = more
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("docker logs %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Stop stops a container, giving it time to cancel its job.
func (d *CLI) Stop(ctx context.Context, name string) error {
	_, err := d.output(ctx, "stop", "--time", "60", name)
	return err
}

// RemoveForce removes a container, and its anonymous volumes, if it exists.
func (d *CLI) RemoveForce(ctx context.Context, name string) {
	_, _ = d.output(ctx, "rm", "--force", "--volumes", name)
}

// RunningJob reports whether a job container's runner has a job: the runner
// starts a Runner.Worker process for each one.
func (d *CLI) RunningJob(ctx context.Context, name string) (bool, error) {
	out, err := d.output(ctx, "top", name)
	return strings.Contains(out, "Runner.Worker"), err
}

// ImageInspect returns an image's ID and labels; ok is false if it doesn't
// exist locally.
func (d *CLI) ImageInspect(ctx context.Context, ref string) (string, map[string]string, bool, error) {
	ids, err := d.output(ctx, "image", "ls", "--quiet", "--no-trunc", ref)
	if err != nil || ids == "" {
		return "", nil, false, err
	}
	out, err := d.output(ctx, "image", "inspect", ref, "--format", "{{json .}}")
	if err != nil {
		return "", nil, false, err
	}
	var raw struct {
		ID     string `json:"Id"`
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return "", nil, false, err
	}
	return raw.ID, raw.Config.Labels, true, nil
}

// Build builds an image from a Dockerfile given on stdin, with contextDir
// as the build context ("" for none).
func (d *CLI) Build(ctx context.Context, tag string, dockerfile []byte, contextDir string, buildArgs, labels map[string]string, out io.Writer) error {
	args := []string{"build", "--pull", "--tag", tag}
	for _, k := range sortedKeys(buildArgs) {
		args = append(args, "--build-arg", k+"="+buildArgs[k])
	}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	if contextDir == "" {
		args = append(args, "-")
	} else {
		args = append(args, "--file", "-", contextDir)
	}
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(dockerfile), out, out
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

// ManagedImages lists repo:tag references in repo built by ghsr.
func (d *CLI) ManagedImages(ctx context.Context, repo string) ([]string, error) {
	out, err := d.output(ctx, "image", "ls", repo, "--filter", "label="+LabelManaged+"=true", "--format", "{{.Repository}}:{{.Tag}}")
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

func envPairs(m map[string]string) []string {
	var out []string
	for _, k := range sortedKeys(m) {
		out = append(out, k+"="+m[k])
	}
	return out
}

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }
