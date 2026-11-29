//go:build unix

package release

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// authLog records the Authorization header of every request a server sees.
type authLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *authLog) add(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, r.Header.Get("Authorization"))
}

func (l *authLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seen...)
}

// redirectingForgejo is a TLS origin that answers /final with content when
// the token is present, and redirects /go to the URL in its "to" query.
func redirectingForgejo(t *testing.T) (*httptest.Server, *authLog) {
	t.Helper()
	log := &authLog{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r)
		switch r.URL.Path {
		case "/final":
			if r.Header.Get("Authorization") != "token "+fakeForgejoToken {
				http.Error(w, "token is required", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte("content"))
		case "/go":
			http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

func redirectClient(srv *httptest.Server) *Forgejo {
	c := srv.Client()
	// A configured CheckRedirect is replaced by reltool's policy.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
	return &Forgejo{BaseURL: srv.URL, HTTP: c, Token: func() (string, error) { return fakeForgejoToken, nil }}
}

func TestForgejoSameOriginRedirectKeepsToken(t *testing.T) {
	srv, log := redirectingForgejo(t)
	fj := redirectClient(srv)
	sum, err := fj.download(context.Background(), srv.URL+"/go?to=/final")
	if err != nil || sum == "" {
		t.Fatalf("download = %q, %v", sum, err)
	}
	if got := log.get(); len(got) != 2 || got[1] != "token "+fakeForgejoToken {
		t.Fatalf("Authorization seen = %q", got)
	}
}

// Go keeps Authorization for the same host on another port; reltool does not.
func TestForgejoRedirectToAnotherPortDropsToken(t *testing.T) {
	srv, _ := redirectingForgejo(t)
	other, otherLog := redirectingForgejo(t) // same 127.0.0.1, another port
	fj := redirectClient(srv)
	_, err := fj.download(context.Background(), srv.URL+"/go?to="+other.URL+"/final")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("download = %v, want the other origin's 401", err)
	}
	if got := otherLog.get(); len(got) != 1 || got[0] != "" {
		t.Fatalf("other port saw Authorization %q", got)
	}
}

// Another host name for the same server is another origin too. Both names
// resolve to the test server, whose certificate covers *.example.com.
func TestForgejoRedirectToAnotherHostDropsToken(t *testing.T) {
	srv, log := redirectingForgejo(t)
	addr := srv.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	base, alias := "https://forgejo.example.com:"+port, "https://alias.example.com:"+port
	fj := &Forgejo{BaseURL: base, HTTP: &http.Client{Transport: tr}, Token: func() (string, error) { return fakeForgejoToken, nil }}
	if _, err := fj.download(context.Background(), base+"/go?to=/final"); err != nil {
		t.Fatalf("same-host redirect: %v", err)
	}
	_, err := fj.download(context.Background(), base+"/go?to="+alias+"/final")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("download = %v, want 401 without the token", err)
	}
	if got := log.get(); len(got) != 4 || got[3] != "" {
		t.Fatalf("Authorization seen = %q", got)
	}
}

// Go keeps Authorization across an https→http downgrade on the same host;
// reltool refuses the redirect.
func TestForgejoRedirectToHTTPIsRefused(t *testing.T) {
	srv, _ := redirectingForgejo(t)
	plainLog := &authLog{}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { plainLog.add(r) }))
	defer plain.Close()
	fj := redirectClient(srv)
	_, err := fj.download(context.Background(), srv.URL+"/go?to="+plain.URL+"/final")
	if err == nil || !strings.Contains(err.Error(), "non-https") || strings.Contains(err.Error(), fakeForgejoToken) {
		t.Fatalf("download = %v", err)
	}
	if got := plainLog.get(); len(got) != 0 {
		t.Fatalf("http server was contacted: %q", got)
	}
}

// API calls follow the same policy as downloads.
func TestForgejoAPIRedirectOffOriginDropsToken(t *testing.T) {
	other, otherLog := redirectingForgejo(t)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	fj := redirectClient(api)
	if r, err := fj.GetRelease(context.Background(), "o/r", 1); r != nil {
		t.Fatalf("redirected API call = %+v, %v", r, err)
	}
	if len(otherLog.get()) == 0 {
		t.Fatal("redirect not followed")
	}
	for _, a := range otherLog.get() {
		if a != "" {
			t.Fatalf("other origin saw Authorization %q", a)
		}
	}
}

func TestForgejoRedirectLimit(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer srv.Close()
	fj := redirectClient(srv)
	if _, err := fj.download(context.Background(), srv.URL+"/loop"); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("download = %v", err)
	}
}

func TestOrigin(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"https://h.example", "https://h.example:443/x", true},
		{"https://H.example/", "https://h.example", true},
		{"https://h.example", "https://h.example:8443", false},
		{"https://h.example", "http://h.example", false},
		{"https://h.example", "https://a.h.example", false},
		{"https://h.example", "https://user@h.example", false},
	} {
		fj := &Forgejo{BaseURL: c.a}
		if got := fj.sameOrigin(c.b); got != c.same {
			t.Errorf("sameOrigin(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// Assets are hashed through the API asset endpoint and downloaded from
// BaseURL by UUID, so a draft's assets verify before the tag exists, and a
// ROOT_URL that differs from BaseURL (here: a configured trailing slash on
// BaseURL, and browser URLs on another host entirely) changes nothing.
func TestForgejoDraftUploadVerifyPublishByAssetEndpoint(t *testing.T) {
	commit := strings.Repeat("c", 40)
	g := newFakeForgejo(t, commit)
	g.root = "https://forgejo.invalid/" // misconfigured ROOT_URL
	fj := g.client()
	fj.BaseURL = g.srv.URL + "/"
	ctx := context.Background()
	const repo, tag = "alexcatdad/scratchpad", "v2026.11.06.2"

	rel, err := fj.CreateDraft(ctx, repo, tag, commit, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var want []string
	for _, n := range []string{"a.zip", "b.dmg"} {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("bytes of "+n), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := fj.UploadAsset(ctx, repo, rel, p); err != nil {
			t.Fatal(err)
		}
		sum, _, _ := hashFile(p)
		want = append(want, sum)
	}
	if _, tagged := g.tags[tag]; tagged {
		t.Fatal("tag exists before publish")
	}
	check := func(stage string, r *GHRelease, err error) {
		t.Helper()
		if err != nil || r == nil || len(r.Assets) != len(want) {
			t.Fatalf("%s: release = %+v, %v", stage, r, err)
		}
		for i, a := range r.Assets {
			if a.SHA256() != want[i] {
				t.Fatalf("%s: asset %s hash %s, want %s", stage, a.Name, a.SHA256(), want[i])
			}
		}
	}
	got, err := fj.GetRelease(ctx, repo, rel.ID)
	check("draft GetRelease", got, err)
	found, err := fj.FindRelease(ctx, repo, tag)
	check("draft FindRelease", found, err)
	if n := g.count("GET /api/v1/repos/alexcatdad/scratchpad/releases/" + strconv.FormatInt(rel.ID, 10) + "/assets/"); n != 4 {
		t.Fatalf("asset endpoint calls = %d, want 4: %v", n, g.calls)
	}
	if n := g.count("GET /attachments/"); n != 4 {
		t.Fatalf("attachment downloads = %d, want 4: %v", n, g.calls)
	}
	if g.count("GET /alexcatdad/scratchpad/releases/download/") != 0 {
		t.Fatal("draft assets fetched by tag URL")
	}
	if err := fj.Publish(ctx, repo, rel.ID); err != nil {
		t.Fatal(err)
	}
	if g.tags[tag] != commit {
		t.Fatalf("tag after publish = %q", g.tags[tag])
	}
	pub, err := fj.GetRelease(ctx, repo, rel.ID)
	check("published", pub, err)
	if pub.Draft {
		t.Fatal("still a draft")
	}
	// The reported URL is kept for the record; it is never fetched.
	if !strings.HasPrefix(pub.Assets[0].URL, "https://forgejo.invalid/alexcatdad/scratchpad/releases/download/"+tag+"/") {
		t.Fatalf("asset URL %s", pub.Assets[0].URL)
	}
}

// Without a UUID the reported download URL is the fallback, and it is
// fetched only on BaseURL's origin.
func TestForgejoHashFallbackNeedsSameOrigin(t *testing.T) {
	commit := strings.Repeat("c", 40)
	g := newFakeForgejo(t, commit)
	fj := g.client()
	fj.BaseURL = g.srv.URL + "/"
	ctx := context.Background()
	rel, err := fj.CreateDraft(ctx, "o/r", "v2026.11.06.1", commit, "")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fj.UploadAsset(ctx, "o/r", rel, p); err != nil {
		t.Fatal(err)
	}
	a := &g.releases[rel.ID].Assets[0]
	g.root = "https://forgejo.invalid/"
	if _, err := fj.hashAsset(ctx, "o/r", rel.ID, a.ID); err != nil {
		t.Fatalf("UUID path: %v", err)
	}
	a.UUID = ""
	if _, err := fj.hashAsset(ctx, "o/r", rel.ID, a.ID); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("cross-origin fallback: %v", err)
	}
	if _, err := fj.hashAsset(ctx, "o/r", rel.ID, 424242); !errors.Is(err, errNotFound) {
		t.Fatalf("unknown asset: %v", err)
	}
}
