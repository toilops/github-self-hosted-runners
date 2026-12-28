package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/service"
)

type runnerOpts struct {
	repo, org      string
	group          string
	name           string
	labels         string
	count          int
	installationID int64
	noCheck        bool
}

func (a *app) runnerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "runner",
		Short: "Add, list and remove runner pools in the config file",
	}

	var o runnerOpts
	add := &cobra.Command{
		Use:   "add",
		Short: "Add a runner pool for another repository or organization",
		Long: `Adds a pool to the config file, using the credential already there. The rest
of the file is left as it is, comments included.

Before writing anything, ghsr checks the credential can manage runners there.
With a GitHub App it also finds the App's installation on that account, and
if there is none, or it lacks access, prints the link to fix it.

The pool starts the next time ghsr does.`,
		Example: `  ghsr runner add --repo you/api --labels api
  ghsr runner add --org your-org --runner-group ghsr --labels your-org-ghsr`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.runnerAdd(cmd, o) },
	}
	f := add.Flags()
	f.StringVar(&o.repo, "repo", "", "repository to serve (owner/name)")
	f.StringVar(&o.org, "org", "", "organization to serve")
	f.StringVar(&o.group, "runner-group", "", "organization runner group (default \"Default\")")
	f.StringVar(&o.name, "name", "", "runner pool name (default: derived from repo or org)")
	f.StringVar(&o.labels, "labels", "", "extra labels, comma-separated (default: the pool name)")
	f.IntVar(&o.count, "count", 1, "runners to keep waiting for jobs")
	f.Int64Var(&o.installationID, "installation-id", 0, "GitHub App installation ID (default: look it up on GitHub)")
	f.BoolVar(&o.noCheck, "no-check", false, "write the config without asking GitHub, when it can't be reached or you can't read the credential")

	list := &cobra.Command{
		Use:   "list",
		Short: "List the runner pools in the config file",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return a.runnerList() },
	}

	remove := &cobra.Command{
		Use:   "remove NAME",
		Short: "Remove a runner pool from the config file",
		Long: `Removes a pool, and the comment directly above it, from the config file and
prints the lines it took out. The rest of the file is left as it is. (The
comment above the first pool stays: it may be about the whole list.)

A running ghsr keeps serving the pool until it restarts. ghsr service restart
--drain lets the pool's running jobs finish first.`,
		Example: `  ghsr runner remove api`,
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return a.runnerRemove(cmd, args[0]) },
	}
	cmd.AddCommand(add, list, remove)
	return cmd
}

func (a *app) runnerAdd(cmd *cobra.Command, o runnerOpts) error {
	if (o.repo == "") == (o.org == "") {
		return usageError{errors.New("pass --repo owner/name or --org name")}
	}
	if o.repo != "" && !repoRE.MatchString(o.repo) {
		return usageError{fmt.Errorf("repository %q: write it as owner/name", o.repo)}
	}
	if o.org != "" && !loginRE.MatchString(o.org) {
		return usageError{fmt.Errorf("organization %q isn't a valid GitHub account name", o.org)}
	}
	if o.group != "" && o.org == "" {
		return usageError{errors.New("--runner-group needs --org: only organizations have runner groups")}
	}
	if o.count < 1 {
		return usageError{errors.New("--count must be at least 1")}
	}
	if o.installationID < 0 {
		return usageError{errors.New("--installation-id must be positive")}
	}
	c, data, err := a.readConfig()
	if err != nil {
		return err
	}
	r := config.Runner{
		Name: o.name, Repository: o.repo, Organization: o.org, RunnerGroup: o.group,
		Labels: splitLabels(o.labels), Count: o.count,
	}
	if r.Name == "" {
		r.Name = defaultPoolName(o.repo, o.org)
	}
	if len(r.Labels) == 0 {
		r.Labels = []string{r.Name}
	}
	if r.Organization != "" && r.RunnerGroup == "" {
		r.RunnerGroup = "Default"
	}
	if i := slices.IndexFunc(c.Runners, func(have config.Runner) bool { return have.Name == r.Name }); i >= 0 {
		return usageError{fmt.Errorf("there is already a runner %q, serving %s; pass --name to call this one something else", r.Name, c.Runners[i].Scope())}
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), checkTimeout)
	defer cancel()
	id, access, unsure := o.installationID, "", false
	if app := c.Auth.GitHubApp; app != nil {
		if o.noCheck && id == 0 {
			id, unsure = likelyInstallation(c, r)
		}
		if !o.noCheck {
			inst, err := a.findInstallation(ctx, c, r, id)
			if err != nil {
				return notAdded(err)
			}
			if inst != nil {
				id, access = inst.ID, inst.HTMLURL
			}
		}
		if id == app.InstallationID {
			id = 0 // the default needs no override
		}
	}
	r.InstallationID = id

	out, err := config.AddRunner(data, r)
	if errors.Is(err, config.ErrLayout) {
		block, yerr := config.RunnerYAML(r)
		if yerr != nil {
			return yerr
		}
		return fmt.Errorf("%s: %w; add this under runners yourself:\n%s", a.configPath, err, block)
	}
	if err != nil {
		return usageError{err}
	}
	if !o.noCheck {
		next, err := config.Parse(out)
		if err != nil {
			return err
		}
		next.Dir = c.Dir
		clientFor, err := a.clients(next)
		if err != nil {
			return notAdded(uncheckedErr{err})
		}
		added := next.Runners[len(next.Runners)-1]
		if err := verifyRunner(ctx, clientFor(added), added); err != nil {
			if access != "" && accessDenied(err) {
				err = fmt.Errorf("%w\nCheck what the App may access there: %s", err, access)
			}
			return notAdded(err)
		}
		fmt.Fprintf(a.out, "runner %q: can manage runners in %s\n", added.Name, added.Scope())
	}
	if err := replaceConfig(a.configPath, data, out); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "added runner %q to %s\n", r.Name, a.configPath)
	if o.noCheck {
		fmt.Fprintln(a.out, "not checked against GitHub; run: ghsr config check")
	}
	if unsure {
		fmt.Fprintf(a.errOut, "warning: no other pool serves %s. The App has a separate installation for each account, so this pool probably needs its own installation_id: remove it and add it again with --installation-id\n", accountOf(r))
	}
	if o.org != "" && o.group == "" {
		fmt.Fprintln(a.out, "it joins the runner group \"Default\", which usually serves every private repository in the organization; to limit it, create a group and pass --runner-group")
	}
	fmt.Fprintf(a.out, "jobs with runs-on: [%s] will run here\n", strings.Join(append([]string{"self-hosted"}, r.Labels...), ", "))
	a.printApply(cmd)
	return nil
}

// uncheckedErr is a failure to make the check, as opposed to a check that
// found the pool can't work.
type uncheckedErr struct{ error }

func (e uncheckedErr) Unwrap() error { return e.error }

// notAdded explains a failed check. It offers --no-check only when the
// check couldn't be made: a pool that failed it wouldn't be served.
func notAdded(err error) error {
	var unchecked uncheckedErr
	var network *url.Error
	var api *github.APIError
	_, limited := github.RateLimited(err)
	if errors.As(err, &unchecked) || errors.As(err, &network) || limited || errors.As(err, &api) && api.Status >= 500 {
		return fmt.Errorf("%w\nThe config wasn't changed. Try again, or pass --no-check to add the pool without checking it", err)
	}
	return fmt.Errorf("%w\nThe config wasn't changed. Fix this on GitHub, then run the command again", err)
}

// accountOf is the user or organization a pool belongs to.
func accountOf(r config.Runner) string {
	if r.Organization != "" {
		return r.Organization
	}
	account, _, _ := strings.Cut(r.Repository, "/")
	return account
}

// likelyInstallation guesses r's installation without asking GitHub: the
// one another pool on the same account uses, else the default, unsure.
func likelyInstallation(c *config.Config, r config.Runner) (id int64, unsure bool) {
	for _, have := range c.Runners {
		if strings.EqualFold(accountOf(have), accountOf(r)) {
			return have.InstallationID, false
		}
	}
	return 0, true
}

// accessDenied reports whether GitHub refused the credential, rather than
// ghsr refusing the pool or GitHub being unreachable.
func accessDenied(err error) bool {
	return slices.ContainsFunc([]int{http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity},
		func(status int) bool { return github.IsStatus(err, status) })
}

// findInstallation looks up the App's installation that serves r: the one
// with the given ID, or else the one on r's account. It returns nil if an
// explicit ID can't be looked up, since the check that follows will tell.
func (a *app) findInstallation(ctx context.Context, c *config.Config, r config.Runner, id int64) (*github.Installation, error) {
	key, _, err := a.appKey(c)
	if err != nil {
		return nil, uncheckedErr{err}
	}
	src, err := github.NewAppTokenSource(c.APIURL, c.Auth.GitHubApp.AppID, 0, key)
	if err != nil {
		return nil, err
	}
	account := accountOf(r)
	list, err := src.Installations(ctx)
	if err != nil && id == 0 {
		return nil, fmt.Errorf("looking up the App's installations: %w", err)
	}
	for _, in := range list {
		if in.ID == id || id == 0 && strings.EqualFold(in.Account.Login, account) {
			return &in, checkPermission(ctx, src, c, r, &in)
		}
	}
	if id != 0 {
		return nil, nil
	}
	app, err := src.App(ctx)
	if err != nil {
		return nil, fmt.Errorf("the GitHub App isn't installed on %s", account)
	}
	return nil, fmt.Errorf("the GitHub App %q isn't installed on %s. Install it: %s/apps/%s/installations/new\nIf GitHub doesn't offer %s there, the App is private to its owner, %s. Use a separate App and config for %s: ghsr -c <file> init",
		app.Name, account, github.WebURL(c.APIURL), app.Slug, account, app.Owner.Login, account)
}

// checkPermission checks in has the permission r's kind of pool needs. An
// App made for repositories can't serve an organization, or the reverse,
// until its owner adds the other permission.
func checkPermission(ctx context.Context, src *github.AppTokenSource, c *config.Config, r config.Runner, in *github.Installation) error {
	perm, name := "administration", "Repository permissions > Administration: Read and write"
	if r.Organization != "" {
		perm, name = "organization_self_hosted_runners", "Organization permissions > Self-hosted runners: Read and write"
	}
	if in.Permissions == nil || in.Permissions[perm] == "write" {
		return nil
	}
	where := "in the App's settings"
	if app, err := src.App(ctx); err == nil {
		where = "at " + github.AppPermissionsURL(github.WebURL(c.APIURL), app)
	}
	return fmt.Errorf("the GitHub App doesn't have the permission this pool needs on %s: %s\nAdd it %s, then accept it for %s at %s\nOr use a separate App and config for this pool, which keeps each App's permissions narrow: ghsr -c <file> init",
		in.Account.Login, name, where, in.Account.Login, in.HTMLURL)
}

func (a *app) runnerList() error {
	c, err := a.loadConfig()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSERVES\tGROUP\tLABELS\tCOUNT")
	for _, r := range c.Runners {
		serves, group := r.Repository, "-"
		if r.Organization != "" {
			serves, group = r.Organization, r.RunnerGroup
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\n", r.Name, serves, group, strings.Join(r.Labels, ","), r.Count)
	}
	return tw.Flush()
}

func (a *app) runnerRemove(cmd *cobra.Command, name string) error {
	c, data, err := a.readConfig()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(c.Runners, func(r config.Runner) bool { return r.Name == name }) {
		names := make([]string, len(c.Runners))
		for i, r := range c.Runners {
			names[i] = r.Name
		}
		return usageError{fmt.Errorf("no runner named %q in %s; it has: %s", name, a.configPath, strings.Join(names, ", "))}
	}
	if len(c.Runners) == 1 {
		return fmt.Errorf("%q is the only runner, and a config needs at least one; to stop serving jobs, stop ghsr instead (Ctrl-C, or ghsr service uninstall)", name)
	}
	out, removed, err := config.RemoveRunner(data, name)
	if errors.Is(err, config.ErrLayout) {
		return fmt.Errorf("%s: %w; remove %q yourself", a.configPath, err, name)
	}
	if err != nil {
		return err
	}
	if err := replaceConfig(a.configPath, data, out); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "removed runner %q from %s:\n%s", name, a.configPath, removed)
	if !bytes.HasSuffix(removed, []byte("\n")) {
		fmt.Fprintln(a.out)
	}
	a.printApply(cmd)
	return nil
}

// printApply says how a config change takes effect.
func (a *app) printApply(cmd *cobra.Command) {
	if m, err := a.serviceManager(cmd, serviceOpts{name: service.DefaultName}, false); err == nil && m.Installed() && owner(m.Spec.Config) == owner(a.configPath) {
		sudo := ""
		if m.Spec.Kind == service.KindSystemdSystem && os.Geteuid() != 0 {
			sudo = "sudo "
		}
		fmt.Fprintf(a.out, "to apply this to the background service once its running jobs finish: %sghsr service restart --drain\n", sudo)
		return
	}
	if pid, ok := lockHolder(owner(a.configPath)); ok {
		fmt.Fprintf(a.out, "ghsr is running (pid %d) with the old config; restart it to apply this\n", pid)
		return
	}
	fmt.Fprintln(a.out, "this takes effect the next time ghsr starts")
}

// readConfig loads the config along with the bytes it was read from.
func (a *app) readConfig() (*config.Config, []byte, error) {
	c, err := a.loadConfig()
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(a.configPath)
	return c, data, err
}

// defaultPoolName names a pool after its repository or organization.
func defaultPoolName(repo, org string) string {
	name := org
	if repo != "" {
		name = repo[strings.Index(repo, "/")+1:]
	}
	return strings.ToLower(name)
}

// splitLabels splits a comma-separated --labels value.
func splitLabels(s string) []string {
	var labels []string
	for _, l := range strings.Split(s, ",") {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}
	return labels
}

// replaceConfig atomically replaces the config file, which must still hold
// before, with after. It keeps the file's mode and owner, and writes through
// a symlink to the file it points at.
func replaceConfig(path string, before, after []byte) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(after)
	if err == nil {
		err = tmp.Chmod(fi.Mode().Perm())
	}
	if err == nil {
		err = keepOwner(tmp, fi)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if now, err := os.ReadFile(path); err != nil {
		return err
	} else if !bytes.Equal(now, before) {
		return fmt.Errorf("%s changed while ghsr was working on it; nothing was written, run the command again", path)
	}
	return os.Rename(tmp.Name(), path)
}
