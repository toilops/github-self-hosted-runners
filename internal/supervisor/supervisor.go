// Package supervisor keeps a pool of ephemeral runners alive: for each slot
// it registers a just-in-time runner from the host, starts a fresh hardened
// container for exactly one job, and repeats.
package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/github"
)

// GitHub is the API surface the supervisor uses.
type GitHub interface {
	GenerateJITConfig(ctx context.Context, scope string, r github.JITRequest) (*github.JITRunner, error)
	DeleteRunner(ctx context.Context, scope string, id int64) error
	RunnerGroupID(ctx context.Context, org, name string) (int64, error)
	RepoIsPrivate(ctx context.Context, repo string) (bool, error)
}

// Docker is the container surface the supervisor uses.
type Docker interface {
	EnsureNetwork(ctx context.Context, name, runner string) (string, error)
	Run(ctx context.Context, s docker.RunSpec, out io.Writer) (int, error)
	RemoveForce(ctx context.Context, name string)
}

// Firewall applies egress rules to a runner network.
type Firewall interface {
	Apply(ctx context.Context, subnet string, allowDNS []string) error
}

// Images keeps the runner image current.
type Images interface {
	Current() string
	Latest(ctx context.Context) (string, error)
	Ensure(ctx context.Context, version string) (bool, error)
}

// Supervisor runs every runner pool in a config.
type Supervisor struct {
	Config *config.Config
	// GitHubFor returns the API client for a runner (App installations can
	// differ per runner).
	GitHubFor func(r config.Runner) GitHub
	Docker    Docker
	Firewall  Firewall // nil when the firewall is off or unavailable
	Images    Images
	Arch      string // x64 or arm64
	Log       *slog.Logger
	// JobOutput receives each container's output, prefixed by runner name.
	JobOutput io.Writer

	// Backoff after a failed registration or container start. Tests shorten it.
	Backoff time.Duration
	// UpdateEvery overrides the auto-update interval (tests).
	UpdateEvery time.Duration
	// Version picked at startup when auto-update is on.
	Version string
}

// NetworkName is the Docker network for a runner pool.
func NetworkName(runner string) string { return "ghsr-" + runner }

type pool struct {
	runner  config.Runner
	gh      GitHub
	groupID int64
	labels  []string
	network string
	subnet  string
}

// Run prepares every pool, then runs until ctx is cancelled. On return all
// containers are stopped and their registrations removed.
func (s *Supervisor) Run(ctx context.Context) error {
	if s.Backoff == 0 {
		s.Backoff = 10 * time.Second
	}
	if s.Version != "" {
		if _, err := s.Images.Ensure(ctx, s.Version); err != nil {
			return err
		}
	}

	var pools []*pool
	for _, r := range s.Config.Runners {
		p, err := s.prepare(ctx, r)
		if err != nil {
			return fmt.Errorf("runner %q: %w", r.Name, err)
		}
		pools = append(pools, p)
	}

	var wg sync.WaitGroup
	for _, p := range pools {
		for i := 1; i <= p.runner.Count; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.slot(ctx, p, i)
			}()
		}
	}
	if every := s.updateInterval(); every > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.autoUpdate(ctx, every)
		}()
	}
	wg.Wait()
	return nil
}

func (s *Supervisor) updateInterval() time.Duration {
	if s.UpdateEvery > 0 {
		return s.UpdateEvery
	}
	switch s.Config.Image.AutoUpdate {
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	}
	return 0
}

func (s *Supervisor) prepare(ctx context.Context, r config.Runner) (*pool, error) {
	gh := s.GitHubFor(r)
	p := &pool{runner: r, gh: gh, groupID: 1, network: NetworkName(r.Name)}
	if r.Repository != "" {
		private, err := gh.RepoIsPrivate(ctx, r.Repository)
		if err != nil {
			return nil, fmt.Errorf("checking %s: %w", r.Repository, err)
		}
		if !private && !r.AllowPublic {
			return nil, fmt.Errorf("%s is public: a pull request from a fork could run code on this machine. Set allow_public: true only if you understand that", r.Repository)
		}
	} else {
		id, err := gh.RunnerGroupID(ctx, r.Organization, r.RunnerGroup)
		if err != nil {
			return nil, err
		}
		p.groupID = id
	}
	p.labels = Labels(s.Arch, r.Labels)
	subnet, err := s.Docker.EnsureNetwork(ctx, p.network, r.Name)
	if err != nil {
		return nil, err
	}
	p.subnet = subnet
	return p, nil
}

// Labels are the runner's labels: self-hosted, linux, the architecture and
// the configured extras, de-duplicated in order.
func Labels(arch string, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range append([]string{"self-hosted", "linux", arch}, extra...) {
		if k := strings.ToLower(l); l != "" && !seen[k] {
			seen[k] = true
			out = append(out, l)
		}
	}
	return out
}

// slot runs one runner after another until ctx is cancelled.
func (s *Supervisor) slot(ctx context.Context, p *pool, n int) {
	container := fmt.Sprintf("ghsr-%s-%d", p.runner.Name, n)
	log := s.Log.With("runner", p.runner.Name, "slot", n)
	failures := 0
	for ctx.Err() == nil {
		err := s.once(ctx, p, container, log)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
			wait := min(s.Backoff*time.Duration(1<<min(failures-1, 5)), 5*time.Minute)
			log.Error("runner failed", "err", err, "retry_in", wait)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		failures = 0
	}
}

// once registers one runner and runs one container to completion.
func (s *Supervisor) once(ctx context.Context, p *pool, container string, log *slog.Logger) error {
	if s.Firewall != nil {
		if err := s.Firewall.Apply(ctx, p.subnet, s.Config.Network.AllowDNS); err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
	}
	// A container left behind by a crash would block the name.
	s.Docker.RemoveForce(ctx, container)

	reg, err := s.register(ctx, p)
	if err != nil {
		return err
	}
	log.Info("registered ephemeral runner", "name", reg.Name, "id", reg.ID, "labels", strings.Join(p.labels, ","))

	spec := docker.RunSpec{
		Name:    container,
		Image:   s.Images.Current(),
		Network: p.network,
		Labels: map[string]string{
			docker.LabelManaged:  "true",
			docker.LabelRunner:   p.runner.Name,
			docker.LabelRunnerID: strconv.FormatInt(reg.ID, 10),
			docker.LabelScope:    p.runner.Scope(),
		},
		Env:       map[string]string{"GHSR_JIT_CONFIG": reg.JITConfig},
		CPUs:      p.runner.Resources.CPUs,
		Memory:    p.runner.Resources.Memory,
		TmpSize:   p.runner.Resources.TmpSize,
		PidsLimit: p.runner.Resources.PidsLimit,
	}
	out := &prefixWriter{w: s.JobOutput, prefix: container + " | "}
	code, runErr := s.Docker.Run(ctx, spec, out)
	out.Flush()

	// A clean exit means the job ran and GitHub removed the ephemeral
	// registration. Anything else (a crash, a stop before any job) may
	// leave it behind.
	if code != 0 || runErr != nil || ctx.Err() != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if err := p.gh.DeleteRunner(dctx, p.runner.Scope(), reg.ID); err != nil && !github.IsStatus(err, http.StatusUnprocessableEntity) {
			log.Warn("could not remove runner registration", "id", reg.ID, "err", err)
		}
		cancel()
	}
	if runErr != nil {
		return fmt.Errorf("container: %w", runErr)
	}
	if ctx.Err() != nil {
		log.Info("stopped", "id", reg.ID)
		return nil
	}
	if code != 0 {
		return fmt.Errorf("container exited with status %d", code)
	}
	log.Info("job finished", "id", reg.ID)
	return nil
}

// register asks for a JIT config, with a fresh name per attempt: the call
// creates a runner, so retrying under the same name after a lost response
// would conflict. An orphan from a lost response stays offline and GitHub
// removes it within a day.
func (s *Supervisor) register(ctx context.Context, p *pool) (*github.JITRunner, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		req := github.JITRequest{
			Name:          p.runner.Name + "-" + randomSuffix(),
			RunnerGroupID: p.groupID,
			Labels:        p.labels,
			WorkFolder:    "_work",
		}
		reg, err := p.gh.GenerateJITConfig(ctx, p.runner.Scope(), req)
		if err == nil {
			if reg.Name == "" {
				reg.Name = req.Name
			}
			return reg, nil
		}
		lastErr = err
		var apiErr *github.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusNotFound) {
			break // permissions or a wrong name; retrying won't help
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * s.Backoff / 2):
		}
	}
	return nil, fmt.Errorf("registering a runner in %s: %w%s", p.runner.Scope(), lastErr, p.runner.PermissionHint())
}

// autoUpdate checks for a newer runner release on a timer and rebuilds the
// image; the next job of every slot starts from it.
func (s *Supervisor) autoUpdate(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		v, err := s.Images.Latest(ctx)
		if err != nil {
			s.Log.Warn("checking for a runner update failed", "err", err)
			continue
		}
		built, err := s.Images.Ensure(ctx, v)
		if err != nil {
			s.Log.Error("updating the runner image failed; keeping the current one", "version", v, "err", err)
			continue
		}
		if built {
			s.Log.Info("runner image updated; new jobs use it", "version", v)
		}
	}
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// prefixWriter prefixes each line written to it.
type prefixWriter struct {
	mu     sync.Mutex
	w      io.Writer
	prefix string
	buf    []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, b...)
	for {
		i := strings.IndexByte(string(p.buf), '\n')
		if i < 0 {
			break
		}
		if _, err := fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.buf[:i]); err != nil {
			return 0, err
		}
		p.buf = p.buf[i+1:]
	}
	return len(b), nil
}

func (p *prefixWriter) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.buf) > 0 {
		fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.buf)
		p.buf = nil
	}
}
