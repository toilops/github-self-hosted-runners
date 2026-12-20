package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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
)

// fakeGitHub answers the API calls ghsr init makes.
type fakeGitHub struct {
	pem         string
	ownerType   string
	ownerLogin  string
	listed      atomic.Int32
	installedOn string
	mu          sync.Mutex
	paths       []string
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
		json.NewEncoder(w).Encode(map[string]any{
			"id": 42, "slug": "ghsr-octo", "name": "ghsr-octo", "html_url": "https://github.com/apps/ghsr-octo",
			"owner": map[string]any{"id": 9, "login": f.ownerLogin, "type": f.ownerType},
			"pem":   f.pem, "client_secret": "cs", "webhook_secret": "ws",
		})
	case r.Method == "GET" && r.URL.Path == "/app/installations":
		// Installed only from the second look on.
		if f.listed.Add(1) == 1 {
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
func browse(t *testing.T, base string, manifest chan<- map[string]any, badState bool) {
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
	if code, _ := get(base + "/created?code=the-code&state=" + url.QueryEscape(state)); code != 200 {
		t.Errorf("created: status %d", code)
	}
	// ghsr may already be done (or have given up) and closed the page.
	if resp, err := http.Get(base + "/installed"); err == nil {
		resp.Body.Close()
	}
}

func newKeyPEM(t *testing.T) string {
	t.Helper()
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func guidedEnv(t *testing.T, gh *fakeGitHub, badState bool) (*app, *bytes.Buffer, chan map[string]any) {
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
		listening: func(base string) { go browse(t, base, manifest, badState) },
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
	if err := runApp(a, "init", "-c", cfg, "--org", "octo", "--key-store", "keychain", "--no-browser"); err != nil {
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
