package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
)

// fakeGitHub answers the API calls ghsr init makes.
type fakeGitHub struct {
	pem         string
	ownerType   string
	ownerLogin  string
	listed      atomic.Int32
	installedOn string
	// installDelay keeps the installation hidden this long after the App
	// is converted.
	installDelay time.Duration
	convertedAt  atomic.Int64
	mu           sync.Mutex
	paths        []string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/users/"):
		fmt.Fprintf(w, `{"type":%q}`, f.ownerType)
	case r.Method == "POST" && r.URL.Path == "/app-manifests/the-code/conversions":
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "no auth expected", 400)
			return
		}
		f.convertedAt.Store(time.Now().UnixNano())
		json.NewEncoder(w).Encode(map[string]any{
			"id": 42, "slug": "ghsr-octo", "name": "ghsr-octo", "html_url": "https://github.com/apps/ghsr-octo",
			"owner": map[string]any{"id": 9, "login": f.ownerLogin, "type": f.ownerType},
			"pem":   f.pem, "client_secret": "cs", "webhook_secret": "ws",
		})
	case r.Method == "GET" && r.URL.Path == "/app/installations":
		// Installed only from the second look on.
		if f.listed.Add(1) == 1 || time.Since(time.Unix(0, f.convertedAt.Load())) < f.installDelay {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprintf(w, `[{"id":7,"account":{"login":"other"}},{"id":77,"account":{"login":%q}}]`, f.installedOn)
	case r.Method == "POST" && r.URL.Path == "/app/installations/77/access_tokens":
		fmt.Fprintf(w, `{"token":"t","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/actions/runners"):
		fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
	case r.Method == "GET" && r.URL.Path == "/repos/octo/app":
		fmt.Fprint(w, `{"private":true}`)
	case r.Method == "GET" && r.URL.Path == "/orgs/octo/actions/runner-groups":
		fmt.Fprint(w, `{"total_count":1,"runner_groups":[{"id":1,"name":"Default","allows_public_repositories":false}]}`)
	default:
		http.Error(w, `{"message":"Not Found"}`, 404)
	}
}

var (
	manifestRE = regexp.MustCompile(`name="manifest" value="([^"]*)"`)
	actionRE   = regexp.MustCompile(`action="([^"]*)"`)
)

// browse plays the person in the browser: open the start page, "create"
// the App (GitHub redirects back with a code), then "install" it.
func browse(t *testing.T, base string, manifest chan<- map[string]any, badState bool, delay time.Duration) {
	get := func(u string) (int, string) {
		resp, err := http.Get(u)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	_, page := get(base + "/")
	m := manifestRE.FindStringSubmatch(page)
	act := actionRE.FindStringSubmatch(page)
	if m == nil || act == nil {
		t.Errorf("start page has no manifest form:\n%s", page)
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &parsed); err != nil {
		t.Error(err)
	}
	parsed["_action"] = html.UnescapeString(act[1])
	manifest <- parsed
	u, _ := url.Parse(html.UnescapeString(act[1]))
	state := u.Query().Get("state")
	if code, _ := get(base + "/created?code=the-code&state=wrong" + state); code != 400 {
		t.Errorf("wrong state: status %d", code)
	}
	if badState {
		return
	}
	time.Sleep(delay)
	if code, _ := get(base + "/created?code=the-code&state=" + url.QueryEscape(state)); code != 200 {
		t.Errorf("created: status %d", code)
	}
}

func newKeyPEM(t *testing.T) string {
	t.Helper()
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func guidedEnv(t *testing.T, gh *fakeGitHub, badState bool) (*app, *bytes.Buffer, chan map[string]any) {
	return guidedEnvDelay(t, gh, badState, 0)
}

func guidedEnvDelay(t *testing.T, gh *fakeGitHub, badState bool, delay time.Duration) (*app, *bytes.Buffer, chan map[string]any) {
	t.Helper()
	srv := httptest.NewTLSServer(gh)
	t.Cleanup(srv.Close)
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
	t.Setenv("SSH_CONNECTION", "")
	manifest := make(chan map[string]any, 1)
	var out bytes.Buffer
	a := &app{out: &out, errOut: &out, secrets: memKeychain()}
	a.guide = &guideHooks{
		apiURL:    srv.URL,
		webURL:    "https://github.example",
		pollEvery: 20 * time.Millisecond,
		listening: func(base string) { go browse(t, base, manifest, badState, delay) },
	}
	return a, &out, manifest
}

func TestGuidedInitRepoWithFile(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "User", ownerLogin: "octo", installedOn: "Octo"}
	a, out, manifest := guidedEnv(t, gh, false)
	cfg := filepath.Join(t.TempDir(), "ghsr", "config.yaml")
	if err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--labels", "app", "--key-store", "file", "--no-browser"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := <-manifest
	if !strings.HasPrefix(m["_action"].(string), "https://github.example/settings/apps/new?state=") {
		t.Errorf("user account App should post to /settings/apps/new: %v", m["_action"])
	}
	perms := m["default_permissions"].(map[string]any)
	if perms["administration"] != "write" || len(perms) != 2 || m["public"] != false {
		t.Errorf("manifest %v", m)
	}
	if hook := m["hook_attributes"].(map[string]any); hook["active"] != false {
		t.Errorf("webhook should be off: %v", hook)
	}
	if _, ok := m["setup_url"]; ok {
		t.Error("setup_url would stay on the App after init")
	}
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	app := c.Auth.GitHubApp
	if app.AppID != 42 || app.InstallationID != 77 || c.Runners[0].Repository != "octo/app" {
		t.Errorf("config %+v %+v", app, c.Runners[0])
	}
	key := filepath.Join(filepath.Dir(cfg), "ghsr-octo.pem")
	if app.PrivateKeyFile != key {
		t.Errorf("key file %q", app.PrivateKeyFile)
	}
	if fi, err := os.Stat(key); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(key); string(b) != gh.pem {
		t.Error("key file differs from the App's key")
	}
	for _, want := range []string{"can manage runners in repos/octo/app", "apps/ghsr-octo/installations/new/permissions?target_id=9", "ghsr secret import"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), "PRIVATE KEY") {
		t.Error("printed a secret")
	}
}

func TestGuidedInitOrgWithKeychain(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "Organization", ownerLogin: "octo", installedOn: "octo"}
	a, out, manifest := guidedEnv(t, gh, false)
	// An existing secret of the default name is left alone.
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := a.storeKeySecret(context.Background(), "keychain", "", 1, []byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := runApp(a, "init", "-c", cfg, "--org", "octo", "--runner-group", "Default", "--key-store", "keychain", "--no-browser"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	m := <-manifest
	if !strings.HasPrefix(m["_action"].(string), "https://github.example/organizations/octo/settings/apps/new?state=") {
		t.Errorf("org App posts to %v", m["_action"])
	}
	if p := m["default_permissions"].(map[string]any); p["organization_self_hosted_runners"] != "write" || p["administration"] != nil {
		t.Errorf("permissions %v", p)
	}
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Auth.GitHubApp.PrivateKeySecret; got != "keychain:ghsr-app-key-42" {
		t.Errorf("secret %q", got)
	}
	if old, _ := a.readSecret("keychain:ghsr-app-key"); string(old) != "old" {
		t.Error("replaced the existing secret")
	}
	if !strings.Contains(out.String(), "can manage runners in orgs/octo") {
		t.Errorf("output:\n%s", out)
	}
}

func TestGuidedInitWrongOwner(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "Organization", ownerLogin: "someone-else"}
	a, out, _ := guidedEnv(t, gh, false)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--key-store", "file", "--no-browser")
	if err == nil || !strings.Contains(err.Error(), "can only be installed on its owner") {
		t.Fatalf("err %v\n%s", err, out)
	}
	if _, err := os.Stat(cfg); err == nil {
		t.Error("wrote a config")
	}
}

func TestGuidedInitTimesOutWithoutCode(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "User", ownerLogin: "octo"}
	a, out, _ := guidedEnv(t, gh, true)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--key-store", "file", "--no-browser", "--timeout", "300ms")
	if err == nil || !strings.Contains(err.Error(), "no App was created") {
		t.Fatalf("err %v\n%s", err, out)
	}
	for _, p := range gh.paths {
		if strings.Contains(p, "conversions") {
			t.Error("converted a code with the wrong state")
		}
	}
}

func TestGuidedInitUsage(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "c.yaml")
	os.WriteFile(existing, []byte("x"), 0o600)
	for _, args := range [][]string{
		{"-c", filepath.Join(dir, "n.yaml")},
		{"-c", filepath.Join(dir, "n.yaml"), "--repo", "nope"},
		{"-c", filepath.Join(dir, "n.yaml"), "--repo", "o/r", "--org", "o"},
		{"-c", filepath.Join(dir, "n.yaml"), "--repo", "o/r", "--key-store", "vault"},
		{"-c", existing, "--repo", "o/r"},
		{"-c", filepath.Join(dir, "n.yaml"), "--repo", "o/r", "--key-store", "file", "--app-owner", "team"},
		{"-c", filepath.Join(dir, "n.yaml"), "--org", "bad/org name", "--key-store", "file"},
		{"-c", filepath.Join(dir, "n.yaml"), "--org", "o", "--key-store", "file", "--timeout", "0s"},
	} {
		a := &app{out: io.Discard, errOut: io.Discard, guide: &guideHooks{apiURL: "https://127.0.0.1:1"}}
		if err := runApp(a, append([]string{"init"}, args...)...); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}
}

func TestDefaultAppName(t *testing.T) {
	if n := defaultAppName(strings.Repeat("a", 40)); len(n) > 34 {
		t.Errorf("%q is longer than GitHub allows", n)
	}
	if n := defaultAppName("Octo"); !strings.HasPrefix(n, "ghsr-octo") {
		t.Errorf("%q", n)
	}
}

// M2: each browser step has its own deadline, and a code that arrives just
// before step 1's still gets exchanged.
func TestGuidedInitPerStepTimeouts(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "User", ownerLogin: "octo", installedOn: "octo", installDelay: 250 * time.Millisecond}
	a, out, _ := guidedEnvDelay(t, gh, false, 280*time.Millisecond)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	start := time.Now()
	if err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--key-store", "file", "--no-browser", "--timeout", "400ms"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if took := time.Since(start); took < 500*time.Millisecond {
		t.Errorf("took %v: the test no longer spans two steps", took)
	}
}

func TestGuidedInitInstallTimeoutPrintsFinish(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "User", ownerLogin: "octo", installedOn: "octo", installDelay: time.Hour}
	a, out, _ := guidedEnv(t, gh, false)
	cfg := filepath.Join(t.TempDir(), "my config.yaml")
	err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--labels", "a,b", "--count", "3", "--name", "pool", "--key-store", "file", "--no-browser", "--timeout", "300ms")
	if err == nil {
		t.Fatalf("want a timeout\n%s", out)
	}
	for _, want := range []string{"timed out", "ghsr config init -c '" + cfg + "' --repo octo/app --name pool --labels a,b --count 3 --app-id 42 --installation-id", "--key " + filepath.Join(filepath.Dir(cfg), "ghsr-octo.pem")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

func TestGuidedInitAppOwnerConflict(t *testing.T) {
	gh := &fakeGitHub{ownerType: "Organization"}
	a, _, _ := guidedEnv(t, gh, false)
	err := runApp(a, "init", "-c", filepath.Join(t.TempDir(), "c.yaml"), "--repo", "octo/app", "--app-owner", "user", "--key-store", "file", "--no-browser")
	if err == nil || !strings.Contains(err.Error(), "is an organization") {
		t.Fatalf("err %v", err)
	}
}

// The secret store fails: the key goes to a chmod 600 file, not lost.
func TestGuidedInitStoreFailureFallsBackToFile(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "User", ownerLogin: "octo", installedOn: "octo"}
	a, out, _ := guidedEnv(t, gh, false)
	a.secrets = &secret.Store{Run: func(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
		if args[0] == "find-generic-password" {
			return nil, secret.ErrNotFound
		}
		return nil, errors.New("keychain is locked")
	}}
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--key-store", "keychain", "--no-browser"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	key := filepath.Join(filepath.Dir(cfg), "ghsr-octo.pem")
	if fi, err := os.Stat(key); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v %v", fi, err)
	}
	c, _ := config.Load(cfg)
	if c.Auth.GitHubApp.PrivateKeyFile != key || !strings.Contains(out.String(), "keychain is locked") {
		t.Errorf("config %+v\n%s", c.Auth.GitHubApp, out)
	}
}

// fakeSystemd stands in for systemctl and systemd-creds, as root.
func fakeSystemd(t *testing.T) *secret.Store {
	dir := t.TempDir()
	return &secret.Store{
		CredDir:  dir,
		Geteuid:  func() int { return 0 },
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "/usr/bin/systemd-creds", nil },
		Run: func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
			switch {
			case name == "systemctl":
				return []byte("systemd 255 (255.4)\n"), nil
			case name == "systemd-creds" && args[0] == "encrypt":
				return nil, os.WriteFile(args[3], append([]byte("enc:"), stdin...), 0o600)
			case name == "systemd-creds" && args[0] == "decrypt":
				b, err := os.ReadFile(args[2])
				return bytes.TrimPrefix(b, []byte("enc:")), err
			}
			return nil, fmt.Errorf("unexpected %s %v", name, args)
		},
	}
}

func TestGuidedInitSystemdAsRoot(t *testing.T) {
	gh := &fakeGitHub{pem: newKeyPEM(t), ownerType: "User", ownerLogin: "octo", installedOn: "octo"}
	a, out, _ := guidedEnv(t, gh, false)
	a.secrets = fakeSystemd(t)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := runApp(a, "init", "-c", cfg, "--repo", "octo/app", "--key-store", "systemd-creds", "--no-browser"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	c, _ := config.Load(cfg)
	if c.Auth.GitHubApp.PrivateKeySecret != "systemd-creds:ghsr-app-key" {
		t.Errorf("secret %q", c.Auth.GitHubApp.PrivateKeySecret)
	}
	if b, _ := os.ReadFile(filepath.Join(a.secrets.CredDir, "ghsr-app-key")); string(b) != "enc:"+gh.pem {
		t.Error("credential not encrypted with the App's key")
	}
	if !strings.Contains(out.String(), "sudo ghsr service install") || !strings.Contains(out.String(), "can manage runners in repos/octo/app") {
		t.Errorf("output:\n%s", out)
	}
}

// M1: a secret that can't be read (locked keychain, failed decrypt) is
// treated as taken, never overwritten.
func TestStoreKeySecretUnreadableIsTaken(t *testing.T) {
	writes := map[string]string{}
	s := &secret.Store{Run: func(_ context.Context, stdin []byte, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "-i":
			for _, line := range strings.Split(strings.TrimSpace(string(stdin)), "\n") {
				f := strings.Fields(line)
				writes[f[5]] = f[len(f)-1]
			}
			return nil, nil
		case "find-generic-password":
			if args[4] == "ghsr-app-key" {
				return nil, errors.New("User interaction is not allowed")
			}
			if v, ok := writes[args[4]]; ok {
				return []byte(v), nil
			}
			return nil, secret.ErrNotFound
		}
		return nil, errors.New("unexpected")
	}}
	a := &app{out: io.Discard, errOut: io.Discard, secrets: s}
	ref, err := a.storeKeySecret(context.Background(), "keychain", "", 42, []byte("key"))
	if err != nil || ref != "keychain:ghsr-app-key-42" {
		t.Fatalf("ref %q err %v", ref, err)
	}
	if _, ok := writes["ghsr-app-key"]; ok {
		t.Error("overwrote the unreadable secret")
	}
	if _, err := a.storeKeySecret(context.Background(), "keychain", "ghsr-app-key", 43, []byte("key")); err == nil {
		t.Error("explicit name that can't be read: want an error")
	}
}

func TestManifestFlowPages(t *testing.T) {
	f := &manifestFlow{state: "s", hosts: []string{"127.0.0.1:9"}, created: make(chan string, 1), postURL: "https://github.example/settings/apps/new?state=s", manifest: "{}"}
	get := func(host, path string) (int, string) {
		r := httptest.NewRequest("GET", "http://"+host+path, nil)
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := get("evil.example:9", "/"); code != http.StatusMisdirectedRequest {
		t.Errorf("foreign Host: %d", code)
	}
	if _, body := get("127.0.0.1:9", "/"); !strings.Contains(body, "Continue to GitHub") {
		t.Errorf("start page:\n%s", body)
	}
	if code, _ := get("127.0.0.1:9", "/created?state=s&code=c1"); code != 200 {
		t.Errorf("created: %d", code)
	}
	if _, body := get("127.0.0.1:9", "/"); strings.Contains(body, "Continue to GitHub") {
		t.Error("start page still offers to create another App")
	}
	if code, _ := get("127.0.0.1:9", "/created?state=s&code=c2"); code != http.StatusConflict {
		t.Errorf("second code: %d", code)
	}
	if c := <-f.created; c != "c1" {
		t.Errorf("code %q", c)
	}
}

func TestSSHTargetUnderSudo(t *testing.T) {
	t.Setenv("USER", "root")
	t.Setenv("SUDO_USER", "anthony")
	if !strings.HasPrefix(sshTarget(), "anthony@") {
		t.Errorf("%q", sshTarget())
	}
}
