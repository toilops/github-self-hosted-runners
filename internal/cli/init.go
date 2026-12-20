package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
)

// storeFile keeps the App key in a chmod 600 file next to the config.
const storeFile = "file"

type guidedOpts struct {
	repo, org  string
	name       string
	labels     string
	count      int
	appName    string
	appOwner   string
	keyStore   string
	secretName string
	port       int
	noBrowser  bool
	force      bool
	timeout    time.Duration
}

// guideHooks replace GitHub, the browser and the terminal in tests.
type guideHooks struct {
	apiURL      string
	webURL      string
	stdin       io.Reader
	interactive bool
	openBrowser func(string) error
	// listening is told the local address once the server is up.
	listening func(base string)
	pollEvery time.Duration
}

func (a *app) guideHooks() *guideHooks {
	if a.guide != nil {
		return a.guide
	}
	fi, err := os.Stdin.Stat()
	return &guideHooks{
		apiURL:      config.DefaultAPIURL,
		webURL:      github.WebURL(config.DefaultAPIURL),
		stdin:       os.Stdin,
		interactive: err == nil && fi.Mode()&os.ModeCharDevice != 0,
		openBrowser: openBrowser,
		listening:   func(string) {},
		pollEvery:   3 * time.Second,
	}
}

func (a *app) initCmd() *cobra.Command {
	var o guidedOpts
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Set up ghsr: create its GitHub App in your browser, store the key, write the config",
		Long: `Walks you through the first setup, in three steps:

  1. Create a GitHub App for ghsr. ghsr opens a page on this machine
     (http://127.0.0.1:PORT) that sends GitHub an App manifest: a private
     App, no webhook, and only the permission runners need (repository
     Administration, or organization Self-hosted runners). You confirm it on
     GitHub, which hands ghsr the App's ID and private key.
  2. Store the private key: systemd credentials on Linux when run as root
     with systemd 250+, the login keychain on macOS, otherwise a chmod 600
     file next to the config (--key-store to choose).
  3. Install the App on the account, then write the config and check that it
     can manage runners where they serve.

The App is owned by the account that owns the runners (the organization, or
your user for a personal repository): a private App can only be installed on
its owner. Creating it in an organization needs an organization owner (or an
App manager).

Browser on another computer (ghsr on a server over SSH)? Forward the port
from that computer while ghsr waits; it prints the command.`,
		Example: `  ghsr init --repo you/app
  ghsr init --org your-org --labels linux,docker
  sudo ghsr init --repo you/app          # Linux system service: key in systemd credentials`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.guidedInit(cmd.Context(), o) },
	}
	f := cmd.Flags()
	f.StringVar(&o.repo, "repo", "", "repository to serve (owner/name)")
	f.StringVar(&o.org, "org", "", "organization to serve")
	f.StringVar(&o.name, "name", "", "runner pool name (default: derived from repo or org)")
	f.StringVar(&o.labels, "labels", "", "extra labels, comma-separated")
	f.IntVar(&o.count, "count", 1, "runners to keep waiting for jobs")
	f.StringVar(&o.appName, "app-name", "", "GitHub App name, unique across GitHub, up to 34 characters (default ghsr-<owner>-<host>)")
	f.StringVar(&o.appOwner, "app-owner", "", "for --repo: whether its owner is a \"user\" or an \"org\" (default: ask GitHub)")
	f.StringVar(&o.keyStore, "key-store", "", "where to keep the private key: "+secret.Systemd+", "+secret.Keychain+" or "+storeFile+" (default: the best this machine offers)")
	f.StringVar(&o.secretName, "secret-name", "", "secret name in the store (default "+defaultKeyName+")")
	f.IntVar(&o.port, "port", 0, "local port for the browser steps (default: any free port)")
	f.BoolVar(&o.noBrowser, "no-browser", false, "print the links instead of opening a browser")
	f.BoolVar(&o.force, "force", false, "overwrite an existing config file")
	f.DurationVar(&o.timeout, "timeout", 30*time.Minute, "give up waiting for the browser steps after this long")
	return cmd
}

var repoRE = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

func (a *app) guidedInit(ctx context.Context, o guidedOpts) error {
	h := a.guideHooks()
	if o.repo == "" && o.org == "" {
		if !h.interactive {
			return usageError{errors.New("pass --repo owner/name or --org name")}
		}
		fmt.Fprint(a.out, "Serve runners for which repository (owner/name) or organization? ")
		line, _ := bufio.NewReader(h.stdin).ReadString('\n')
		line = strings.TrimSpace(line)
		if strings.Contains(line, "/") {
			o.repo = line
		} else {
			o.org = line
		}
	}
	if (o.repo == "") == (o.org == "") {
		return usageError{errors.New("pass --repo owner/name or --org name")}
	}
	if o.repo != "" && !repoRE.MatchString(o.repo) {
		return usageError{fmt.Errorf("--repo %q: write it as owner/name", o.repo)}
	}
	if _, err := os.Stat(a.configPath); err == nil && !o.force {
		return fmt.Errorf("%s already exists; pass --force to replace it, or -c to write another file", a.configPath)
	}
	store, err := a.pickKeyStore(ctx, o.keyStore)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	api := github.NewClient(h.apiURL, nil)
	owner, appOrg := o.org, o.org
	if o.repo != "" {
		owner, _, _ = strings.Cut(o.repo, "/")
		switch o.appOwner {
		case "org":
			appOrg = owner
		case "user":
		case "":
			typ, err := api.AccountType(ctx, owner)
			if err != nil {
				return fmt.Errorf("looking up %s on GitHub: %w; pass --app-owner user or --app-owner org", owner, err)
			}
			if typ == "Organization" {
				appOrg = owner
			}
		default:
			return usageError{fmt.Errorf("--app-owner %q: use user or org", o.appOwner)}
		}
	}
	if o.appName == "" {
		o.appName = defaultAppName(owner)
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", o.port))
	if err != nil {
		return fmt.Errorf("starting the local page for the browser: %w", err)
	}
	base := "http://" + ln.Addr().String()
	homepage := h.webURL + "/" + owner
	if o.repo != "" {
		homepage = h.webURL + "/" + o.repo
	}
	m := github.Manifest{
		Name:               o.appName,
		URL:                homepage,
		Description:        "Registers just-in-time self-hosted runners for ghsr (github.com/toilops/github-self-hosted-runners).",
		HookAttributes:     github.HookAttributes{URL: homepage, Active: false},
		RedirectURL:        base + "/created",
		SetupURL:           base + "/installed",
		Public:             false,
		DefaultPermissions: github.RunnerPermissions(o.org != ""),
		DefaultEvents:      []string{},
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		return err
	}
	state, err := randomHex(16)
	if err != nil {
		return err
	}
	perm := "repository Administration (read and write), which GitHub requires for repository runners"
	if o.org != "" {
		perm = "organization Self-hosted runners (read and write)"
	}
	flow := &manifestFlow{
		postURL: github.ManifestPostURL(h.webURL, appOrg, state), manifest: string(manifest),
		appName: o.appName, permission: perm, owner: owner, state: state,
		created: make(chan string, 1), installed: make(chan struct{}, 1),
	}
	srv := &http.Server{Handler: flow, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	defer srv.Close()

	signIn := owner
	if appOrg != "" {
		signIn = "an owner of the " + appOrg + " organization"
	}
	fmt.Fprintf(a.out, "\nStep 1 of 3: create the GitHub App\n  Open %s/ in a browser signed in to GitHub as %s,\n  click \"Continue to GitHub\", then \"Create GitHub App for ...\".\n", base, signIn)
	useBrowser := os.Getenv("SSH_CONNECTION") == "" && !o.noBrowser && h.openBrowser != nil
	if !useBrowser || h.openBrowser(base+"/") != nil {
		useBrowser = false
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		fmt.Fprintf(a.out, "  Browser on another computer? Forward the port from there first:\n    ssh -L %s:127.0.0.1:%s %s\n", port, port, sshTarget())
	}
	fmt.Fprintln(a.out, "  waiting for GitHub...")
	h.listening(base)

	var code string
	select {
	case code = <-flow.created:
	case <-ctx.Done():
		return fmt.Errorf("no App was created (%w); run ghsr init again when ready", context.Cause(ctx))
	}
	creds, err := api.ConvertManifest(ctx, code)
	if err != nil {
		return fmt.Errorf("fetching the new App's key from GitHub: %w", err)
	}
	fmt.Fprintf(a.out, "  created App %q (ID %d): %s\n", creds.Name, creds.ID, creds.HTMLURL)
	if !strings.EqualFold(creds.Owner.Login, owner) {
		return fmt.Errorf("the App was created under %s, but the runners serve %s, and a private App can only be installed on its owner. Delete it (%s, Advanced) and run ghsr init again signed in as %s", creds.Owner.Login, owner, creds.HTMLURL, signIn)
	}

	ref, keyFile, err := a.saveAppKey(ctx, store, o.secretName, creds)
	if err != nil {
		return err
	}
	keyArg := "--key-secret " + ref
	if keyFile != "" {
		keyArg = "--key " + keyFile
	}
	scopeArg := "--org " + o.org
	if o.repo != "" {
		scopeArg = "--repo " + o.repo
	}

	installURL := fmt.Sprintf("%s/apps/%s/installations/new/permissions?target_id=%d", h.webURL, creds.Slug, creds.Owner.ID)
	choose := "the repositories you like (ghsr's tokens only touch the organization's runner settings)"
	if o.repo != "" {
		choose = "\"Only select repositories\" and pick " + o.repo
	}
	fmt.Fprintf(a.out, "\nStep 2 of 3: install the App on %s\n  Open %s\n  and choose %s, then Install.\n  waiting for the installation...\n", owner, installURL, choose)
	if useBrowser {
		_ = h.openBrowser(installURL)
	}
	src, err := github.NewAppTokenSource(h.apiURL, creds.ID, 0, []byte(creds.PEM))
	if err != nil {
		return err
	}
	inst, err := waitInstallation(ctx, src, owner, flow.installed, h.pollEvery)
	if err != nil {
		return fmt.Errorf("%w\nThe App and its key are kept. Install it at %s, then finish with:\n  ghsr config init %s --app-id %d --installation-id <the number at the end of the installation's URL> %s",
			err, installURL, scopeArg, creds.ID, keyArg)
	}
	fmt.Fprintf(a.out, "  installed on %s (installation %d)\n", inst.Account.Login, inst.ID)

	fmt.Fprintln(a.out, "\nStep 3 of 3: write the config")
	if err := a.writeStarter(initOpts{
		repo: o.repo, org: o.org, name: o.name, labels: o.labels, count: o.count,
		appID: creds.ID, installationID: inst.ID, keyFile: keyFile, keySecret: ref, force: o.force, apiURL: nonDefault(h.apiURL),
	}); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "  wrote %s\n", a.configPath)
	if err := a.checkRunners(ctx); err != nil {
		return fmt.Errorf("the config is written, but: %w\nFix it on GitHub (%s), then run: ghsr config check", err, installURL)
	}

	var next string
	switch store {
	case secret.Systemd:
		next = "try it: sudo ghsr up\nor run it in the background, at boot: sudo ghsr service install"
	default:
		next = "try it: ghsr up\nor run it in the background, at boot: ghsr service install"
	}
	if keyFile != "" {
		next += "\nlater, to keep the key encrypted: ghsr secret import " + keyFile + " --remove-source"
	}
	labels := "self-hosted"
	if c, err := a.loadConfig(); err == nil && len(c.Runners) > 0 {
		labels = strings.Join(append([]string{"self-hosted"}, c.Runners[0].Labels...), ", ")
	}
	fmt.Fprintf(a.out, "\nDone. Jobs with runs-on: [%s] will run here once ghsr is up.\n%s\n", labels, next)
	return nil
}

// checkRunners tests the written config the way config check does.
func (a *app) checkRunners(ctx context.Context) error {
	c, err := a.loadConfig()
	if err != nil {
		return err
	}
	clientFor, err := a.clients(c)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range c.Runners {
		if err := verifyRunner(ctx, clientFor(r), r); err != nil {
			errs = append(errs, err)
			continue
		}
		fmt.Fprintf(a.out, "  runner %q: can manage runners in %s\n", r.Name, r.Scope())
	}
	return errors.Join(errs...)
}

// pickKeyStore checks the chosen store works here, or picks the best one:
// the keychain on macOS, systemd credentials for root on systemd 250+, or
// a file.
func (a *app) pickKeyStore(ctx context.Context, choice string) (string, error) {
	darwinSudo := runtime.GOOS == "darwin" && os.Geteuid() == 0
	switch choice {
	case "":
		if runtime.GOOS == "darwin" && !darwinSudo {
			return secret.Keychain, nil
		}
		if runtime.GOOS == "linux" && os.Geteuid() == 0 && a.secretStore().CheckSystemd(ctx) == nil {
			return secret.Systemd, nil
		}
		return storeFile, nil
	case storeFile:
		return storeFile, nil
	case secret.Keychain:
		if darwinSudo {
			return "", errors.New("under sudo the key would go to root's keychain, which the LaunchAgent never reads: run ghsr init without sudo")
		}
		return choice, nil
	case secret.Systemd:
		if err := a.secretStore().CheckSystemd(ctx); err != nil {
			return "", err
		}
		return choice, nil
	}
	return "", usageError{fmt.Errorf("--key-store %q: use %s, %s or %s", choice, secret.Systemd, secret.Keychain, storeFile)}
}

// saveAppKey stores the new App's private key right away, before the
// installation step, so it isn't lost if that is interrupted. It returns
// the secret reference, or the key file. If the secret store fails, the key
// goes to a file rather than being lost.
func (a *app) saveAppKey(ctx context.Context, store, name string, creds *github.AppCredentials) (ref, file string, err error) {
	pem := []byte(creds.PEM)
	if store != storeFile {
		ref, err = a.storeKeySecret(ctx, store, name, creds.ID, pem)
		if err == nil {
			where := "the login keychain"
			if store == secret.Systemd {
				where = secret.CredPath(strings.TrimPrefix(ref, secret.Systemd+":"))
			}
			fmt.Fprintf(a.out, "  stored its private key as %s, in %s\n", ref, where)
			return ref, "", nil
		}
		fmt.Fprintf(a.errOut, "  couldn't store the key in %s (%v); saving it to a file instead\n", store, err)
	}
	dir := filepath.Dir(a.configPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	file, err = filepath.Abs(filepath.Join(dir, creds.Slug+".pem"))
	if err != nil {
		return "", "", err
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", fmt.Errorf("saving the App's private key: %w; generate a new key on %s instead", err, creds.HTMLURL)
	}
	if _, err := f.Write(pem); err != nil {
		f.Close()
		return "", "", err
	}
	if err := f.Close(); err != nil {
		return "", "", err
	}
	fmt.Fprintf(a.out, "  saved its private key to %s (chmod 600)\n", file)
	return "", file, nil
}

func (a *app) storeKeySecret(ctx context.Context, store, name string, appID int64, pem []byte) (string, error) {
	s := a.secretStore()
	explicit := name != ""
	if !explicit {
		name = defaultKeyName
	}
	r, err := secret.Parse(store + ":" + name)
	if err != nil {
		return "", usageError{err}
	}
	// Never replace a key another config may still use: pick a new name.
	if _, err := s.Read(ctx, r); err == nil {
		if explicit {
			return "", fmt.Errorf("%s already exists; choose another --secret-name, or delete it with ghsr secret delete", r)
		}
		r.Name = fmt.Sprintf("%s-%d", defaultKeyName, appID)
	}
	if err := s.Write(ctx, r, pem); err != nil {
		return "", err
	}
	back, err := s.Read(ctx, r)
	if err != nil {
		return "", fmt.Errorf("stored %s but can't read it back: %w", r, err)
	}
	if !bytes.Equal(bytes.TrimSpace(back), bytes.TrimSpace(pem)) {
		return "", fmt.Errorf("stored %s but it reads back different", r)
	}
	return r.String(), nil
}

// waitInstallation polls the App's installations until it is installed on
// owner. GitHub's redirect to /installed only makes it look sooner: the
// installation is always confirmed through the API.
func waitInstallation(ctx context.Context, src *github.AppTokenSource, owner string, installed <-chan struct{}, every time.Duration) (*github.Installation, error) {
	t := time.NewTicker(every)
	defer t.Stop()
	var lastErr error
	for {
		list, err := src.Installations(ctx)
		lastErr = err
		for _, in := range list {
			if strings.EqualFold(in.Account.Login, owner) {
				return &in, nil
			}
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("the App wasn't installed on %s in time (last error: %v)", owner, lastErr)
			}
			return nil, fmt.Errorf("the App wasn't installed on %s in time", owner)
		case <-installed:
		case <-t.C:
		}
	}
}

// manifestFlow serves the local pages of the manifest flow: the start page
// posting the manifest to GitHub, and the two pages GitHub redirects to.
type manifestFlow struct {
	postURL, manifest   string
	appName, permission string
	owner, state        string
	created             chan string
	installed           chan struct{}
}

var startPage = template.Must(template.New("start").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>ghsr init</title>
<meta name="viewport" content="width=device-width, initial-scale=1"></head>
<body style="font-family:system-ui,sans-serif;max-width:40em;margin:3em auto;padding:0 1em;line-height:1.5">
<h1>Create the GitHub App for ghsr</h1>
<p>GitHub will ask you to confirm a new <b>private</b> App, <b>{{.Name}}</b>, owned by <b>{{.Owner}}</b>.
It has no webhook and one permission: {{.Permission}}.</p>
<p>If GitHub says the name is taken, change it there.</p>
<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button type="submit" style="font-size:1.1em;padding:.5em 1em">Continue to GitHub</button>
</form>
</body></html>
`))

var donePage = template.Must(template.New("done").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>ghsr init</title></head>
<body style="font-family:system-ui,sans-serif;max-width:40em;margin:3em auto;padding:0 1em;line-height:1.5">
<h1>{{.Title}}</h1><p>{{.Text}}</p>
</body></html>
`))

func (f *manifestFlow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	done := func(status int, title, text string) {
		w.WriteHeader(status)
		_ = donePage.Execute(w, map[string]string{"Title": title, "Text": text})
	}
	switch r.URL.Path {
	case "/":
		_ = startPage.Execute(w, map[string]any{
			"Name": f.appName, "Owner": f.owner, "Permission": f.permission,
			"Action": f.postURL, "Manifest": f.manifest,
		})
	case "/created":
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.state)) != 1 || q.Get("code") == "" {
			done(http.StatusBadRequest, "This link isn't from this ghsr init", "Start again from the page ghsr printed in the terminal.")
			return
		}
		select {
		case f.created <- q.Get("code"):
		default:
		}
		done(http.StatusOK, "App created", "Go back to the terminal: ghsr prints the link to install it.")
	case "/installed":
		select {
		case f.installed <- struct{}{}:
		default:
		}
		done(http.StatusOK, "App installed", "You can close this tab: ghsr init finishes in the terminal.")
	default:
		http.NotFound(w, r)
	}
}

// defaultAppName is ghsr-<owner>-<host>, cut to GitHub's 34 characters.
func defaultAppName(owner string) string {
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(strings.ToLower(host), ".")
	name := "ghsr-" + strings.ToLower(owner)
	if host != "" {
		name += "-" + host
	}
	if len(name) > 34 {
		name = strings.TrimRight(name[:34], "-")
	}
	return name
}

// sshTarget is how the person probably reaches this host, for the port
// forwarding hint.
func sshTarget() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "this-host"
	}
	if u := os.Getenv("USER"); u != "" {
		return u + "@" + host
	}
	return host
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// openBrowser opens url in the desktop's browser, when there is one.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch {
	case runtime.GOOS == "darwin":
		cmd = exec.Command("open", url)
	case os.Geteuid() == 0:
		return errors.New("not opening a browser as root")
	case os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "":
		cmd = exec.Command("xdg-open", url)
	default:
		return errors.New("no desktop")
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func nonDefault(apiURL string) string {
	if apiURL == config.DefaultAPIURL {
		return ""
	}
	return apiURL
}
