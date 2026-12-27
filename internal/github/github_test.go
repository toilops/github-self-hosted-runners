package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

func TestAppJWTVerifies(t *testing.T) {
	k, keyPEM := newKey(t)
	src, err := NewAppTokenSource("https://api.example", 42, 7, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := src.JWT()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss      string
		Iat, Exp int64
	}
	_ = json.Unmarshal(claims, &c)
	if c.Iss != "42" || c.Exp-c.Iat != 600 {
		t.Errorf("claims %+v", c)
	}
}

func TestPKCS8Key(t *testing.T) {
	k, _ := newKey(t)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	if _, err := ParsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePrivateKey([]byte("nope")); err == nil {
		t.Fatal("want error for non-PEM")
	}
}

func TestInstallationTokenCachedAndRefreshed(t *testing.T) {
	_, keyPEM := newKey(t)
	var mints atomic.Int32
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/7/access_tokens" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			http.Error(w, "no jwt", http.StatusUnauthorized)
			return
		}
		n := mints.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"token": "ghs_" + string(rune('0'+n)), "expires_at": now.Add(time.Hour)})
	}))
	defer srv.Close()
	src, _ := NewAppTokenSource(srv.URL, 42, 7, keyPEM)
	src.client.HTTP = srv.Client()
	src.now = func() time.Time { return now }
	ctx := context.Background()
	a, _ := src.Token(ctx)
	b, _ := src.Token(ctx)
	if a != b || mints.Load() != 1 {
		t.Fatalf("token not cached: %q %q (%d mints)", a, b, mints.Load())
	}
	now = now.Add(56 * time.Minute) // within 5 minutes of expiry
	c, err := src.Token(ctx)
	if err != nil || c == a || mints.Load() != 2 {
		t.Fatalf("token not refreshed: %q %v (%d mints)", c, err, mints.Load())
	}
}

func TestInstallationToken4xxNotRetried(t *testing.T) {
	_, keyPEM := newKey(t)
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(404)
		io.WriteString(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()
	src, _ := NewAppTokenSource(srv.URL, 42, 7, keyPEM)
	src.client.HTTP = srv.Client()
	if _, err := src.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("4xx retried %d times", calls.Load())
	}
}

func TestJITAndDelete(t *testing.T) {
	var got JITRequest
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pat" {
			http.Error(w, "auth", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/orgs/octo/actions/runners/generate-jitconfig":
			json.NewDecoder(r.Body).Decode(&got)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{
				"runner":             map[string]any{"id": 99, "name": got.Name, "labels": []map[string]string{{"name": "self-hosted"}}},
				"encoded_jit_config": "abc",
			})
		case r.Method == "DELETE" && r.URL.Path == "/orgs/octo/actions/runners/99":
			w.WriteHeader(204)
		case r.Method == "DELETE":
			w.WriteHeader(404)
		case r.URL.Path == "/orgs/octo/actions/runner-groups":
			json.NewEncoder(w).Encode(map[string]any{"runner_groups": []map[string]any{{"id": 1, "name": "Default", "allows_public_repositories": true}, {"id": 5, "name": "CI"}}})
		case r.URL.Path == "/orgs/octo/actions/runner-groups/1":
			json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": "Default", "allows_public_repositories": true})
		case r.URL.Path == "/repos/octo/pub":
			json.NewEncoder(w).Encode(map[string]any{"private": false, "visibility": "public"})
		case r.URL.Path == "/repos/octo/int":
			json.NewEncoder(w).Encode(map[string]any{"private": false, "visibility": "internal"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, StaticToken(" pat\n"))
	c.HTTP = srv.Client()
	ctx := context.Background()

	j, err := c.GenerateJITConfig(ctx, "orgs/octo", JITRequest{Name: "r-1", RunnerGroupID: 5, Labels: []string{"self-hosted", "linux"}})
	if err != nil {
		t.Fatal(err)
	}
	if j.ID != 99 || j.JITConfig != "abc" || got.WorkFolder != "_work" || got.RunnerGroupID != 5 {
		t.Errorf("jit %+v req %+v", j, got)
	}
	if err := c.DeleteRunner(ctx, "orgs/octo", 99); err != nil {
		t.Error(err)
	}
	if err := c.DeleteRunner(ctx, "orgs/octo", 100); err != nil {
		t.Errorf("404 on delete should be nil: %v", err)
	}
	if g, err := c.RunnerGroupByName(ctx, "octo", "ci"); err != nil || g.ID != 5 || g.AllowsPublicRepositories {
		t.Errorf("group %+v %v", g, err)
	}
	if g, err := c.RunnerGroupByID(ctx, "octo", 1); err != nil || !g.AllowsPublicRepositories {
		t.Errorf("group by id %+v %v", g, err)
	}
	if _, err := c.RunnerGroupByName(ctx, "octo", "nope"); err == nil {
		t.Error("want error for unknown group")
	}
	if p, err := c.RepoIsPrivate(ctx, "octo/pub"); err != nil || p {
		t.Errorf("public repo: %v %v", p, err)
	}
	if p, _ := c.RepoIsPrivate(ctx, "octo/int"); !p {
		t.Error("internal repos count as private")
	}
	_, err = c.GenerateJITConfig(ctx, "repos/octo/none", JITRequest{Name: "x"})
	if !IsStatus(err, 404) {
		t.Errorf("want 404 APIError, got %v", err)
	}
}

func TestScopedInstallationToken(t *testing.T) {
	_, keyPEM := newKey(t)
	var bodies []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.URL.Path+" "+string(b))
		json.NewEncoder(w).Encode(map[string]any{"token": "t", "expires_at": time.Now().Add(time.Hour)})
	}))
	defer srv.Close()
	src, _ := NewAppTokenSource(srv.URL, 42, 7, keyPEM)
	src.client.HTTP = srv.Client()
	ctx := context.Background()
	src.Scoped(9, ScopeForRepo("octo/ui")).Token(ctx)
	src.Scoped(7, ScopeForOrg()).Token(ctx)
	want := []string{
		`/app/installations/9/access_tokens {"repositories":["ui"],"permissions":{"administration":"write","metadata":"read"}}`,
		`/app/installations/7/access_tokens {"permissions":{"organization_self_hosted_runners":"write"}}`,
	}
	if strings.Join(bodies, "\n") != strings.Join(want, "\n") {
		t.Errorf("token requests:\n%s", strings.Join(bodies, "\n"))
	}
}

func TestRateLimits(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		status  int
		headers map[string]string
		message string
		want    bool
	}{
		"permission":   {403, nil, "Resource not accessible by integration", false},
		"primary":      {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(now.Add(2 * time.Minute).Unix())}, "API rate limit exceeded", true},
		"secondary":    {403, map[string]string{"Retry-After": "30"}, "You have exceeded a secondary rate limit", true},
		"429":          {429, nil, "", true},
		"message only": {403, nil, "You have exceeded a secondary rate limit", true},
		"server error": {502, nil, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				json.NewEncoder(w).Encode(map[string]string{"message": tc.message})
			}))
			defer srv.Close()
			c := NewClient(srv.URL, StaticToken("pat"))
			c.HTTP = srv.Client()
			_, err := c.GenerateJITConfig(context.Background(), "repos/o/r", JITRequest{Name: "x"})
			d, ok := RateLimited(err)
			if ok != tc.want || (ok && d <= 0) {
				t.Errorf("RateLimited = %v %v (err %v)", d, ok, err)
			}
		})
	}
}

func TestReleaseByTag(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/actions/runner/releases/tags/v2.339.1" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(404)
			return
		}
		io.WriteString(w, `{"tag_name":"v2.339.1","prerelease":false,"draft":false,"published_at":"2026-12-01T00:00:00Z"}`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, nil)
	c.HTTP = srv.Client()
	r, err := c.ReleaseByTag(context.Background(), "actions/runner", "v2.339.1")
	if err != nil || r.Prerelease || r.PublishedAt.IsZero() {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestCheckPrivateFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "token")
	os.WriteFile(p, []byte("pat\n"), 0o644)
	if _, err := ReadTokenFile(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("world-readable token accepted: %v", err)
	}
	os.Chmod(p, 0o600)
	tok, err := ReadTokenFile(p)
	if err != nil || tok != "pat" {
		t.Fatalf("%q %v", tok, err)
	}
}

func TestAppAndClockSkew(t *testing.T) {
	_, keyPEM := newKey(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			w.Header().Set("Date", time.Now().Add(-90*time.Second).UTC().Format(http.TimeFormat))
		case r.URL.Path == "/app" && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey"):
			json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "my-ghsr", "owner": map[string]any{"login": "octo"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	src, _ := NewAppTokenSource(srv.URL, 42, 7, keyPEM)
	src.client.HTTP = srv.Client()
	app, err := src.App(context.Background())
	if err != nil || app.Slug != "my-ghsr" || app.Owner.Login != "octo" {
		t.Fatalf("App = %+v, %v", app, err)
	}
	c := NewClient(srv.URL, nil)
	c.HTTP = srv.Client()
	skew, err := c.ClockSkew(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if skew < 88*time.Second || skew > 92*time.Second {
		t.Errorf("skew %s, want about 90s", skew)
	}
}

func TestInstallationsReadsEveryPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := 100
		if r.URL.Query().Get("page") == "2" {
			n = 1
		}
		list := make([]Installation, n)
		list[n-1].ID = int64(n)
		json.NewEncoder(w).Encode(list)
	}))
	defer srv.Close()
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	src := &AppTokenSource{client: NewClient(srv.URL, nil), key: k, now: time.Now}
	if list, err := src.Installations(context.Background()); err != nil || len(list) != 101 || list[100].ID != 1 {
		t.Errorf("%d installations, %v", len(list), err)
	}
}
