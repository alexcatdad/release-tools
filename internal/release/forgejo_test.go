//go:build unix

package release

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/alexcatdad/release-tools/internal/contract"
)

const fakeForgejoToken = "fj-secret-token-0123456789"

// fakeForgejo is an in-memory Forgejo REST API (the subset reltool uses).
// Like real Forgejo it lists drafts to writers, accepts duplicate asset
// names, reports no digests, lets published assets be edited (reltool
// must never do so; tests check the call log), and creates the tag when a
// draft is published.
type fakeForgejo struct {
	mu       sync.Mutex
	srv      *httptest.Server
	commits  map[string]bool
	tags     map[string]string
	releases map[int64]*fjFakeRelease
	files    map[string][]byte // attachment uuid -> content
	nextID   int64
	calls    []string
	faults   map[string]int
	// root is the ROOT_URL Forgejo builds browser URLs from; it ends in a
	// slash like Forgejo's AppURL. Default: the server URL.
	root string
}

type fjFakeAsset struct {
	ID   int64
	Name string
	UUID string
}

type fjFakeRelease struct {
	ID     int64
	Tag    string
	Target string
	Draft  bool
	Assets []fjFakeAsset
}

func newFakeForgejo(t *testing.T, commits ...string) *fakeForgejo {
	t.Helper()
	g := &fakeForgejo{commits: map[string]bool{}, tags: map[string]string{}, releases: map[int64]*fjFakeRelease{},
		files: map[string][]byte{}, nextID: 500, faults: map[string]int{}}
	for _, c := range commits {
		g.commits[c] = true
	}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	g.root = g.srv.URL + "/"
	return g
}

func (g *fakeForgejo) client() *Forgejo {
	return &Forgejo{BaseURL: g.srv.URL, HTTP: g.srv.Client(), Token: func() (string, error) { return fakeForgejoToken, nil }}
}

func (g *fakeForgejo) count(prefix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

var fjRoute = regexp.MustCompile(`^/api/v1/repos/([^/]+)/([^/]+)/(.+)$`)

func (g *fakeForgejo) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (g *fakeForgejo) assetView(owner, repo string, r *fjFakeRelease, a fjFakeAsset) map[string]any {
	u := g.root + "attachments/" + a.UUID
	if !r.Draft {
		u = g.root + owner + "/" + repo + "/releases/download/" + r.Tag + "/" + a.Name
	}
	return map[string]any{"id": a.ID, "name": a.Name, "size": len(g.files[a.UUID]),
		"uuid": a.UUID, "browser_download_url": u}
}

func (g *fakeForgejo) view(owner, repo string, r *fjFakeRelease) map[string]any {
	assets := []map[string]any{}
	for _, a := range r.Assets {
		assets = append(assets, g.assetView(owner, repo, r, a))
	}
	return map[string]any{"id": r.ID, "tag_name": r.Tag, "target_commitish": r.Target, "draft": r.Draft,
		"html_url": g.root + owner + "/" + repo + "/releases/tag/" + r.Tag, "assets": assets}
}

func (g *fakeForgejo) serve(w http.ResponseWriter, req *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if req.Header.Get("Authorization") != "token "+fakeForgejoToken {
		g.json(w, http.StatusUnauthorized, map[string]string{"message": "token is required"})
		return
	}
	g.calls = append(g.calls, req.Method+" "+req.URL.Path)
	// Fault keys use the path with every number replaced by N, e.g.
	// "PATCH /api/vN/repos/o/r/releases/N".
	op := req.Method + " " + regexp.MustCompile(`[0-9]+`).ReplaceAllString(req.URL.Path, "N")
	if g.faults[op] > 0 {
		g.faults[op]--
		g.json(w, http.StatusBadGateway, map[string]string{"message": "injected"})
		return
	}
	// Downloads: draft attachments and published release assets.
	if uuid, ok := strings.CutPrefix(req.URL.Path, "/attachments/"); ok {
		if data, ok := g.files[uuid]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, req)
		return
	}
	if m := regexp.MustCompile(`^/([^/]+)/([^/]+)/releases/download/([^/]+)/([^/]+)$`).FindStringSubmatch(req.URL.Path); m != nil {
		for _, r := range g.releases {
			if _, tagged := g.tags[r.Tag]; tagged && r.Tag == m[3] && !r.Draft {
				for _, a := range r.Assets {
					if a.Name == m[4] {
						_, _ = w.Write(g.files[a.UUID])
						return
					}
				}
			}
		}
		http.NotFound(w, req)
		return
	}
	m := fjRoute.FindStringSubmatch(req.URL.Path)
	if m == nil {
		http.NotFound(w, req)
		return
	}
	owner, repo, rest := m[1], m[2], m[3]
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 3 && parts[0] == "git" && parts[1] == "commits" && req.Method == http.MethodGet:
		if g.commits[parts[2]] {
			g.json(w, 200, map[string]any{"sha": parts[2]})
			return
		}
		g.json(w, 422, map[string]string{"message": "object does not exist"})
	case len(parts) == 2 && parts[0] == "tags" && req.Method == http.MethodGet:
		if c, ok := g.tags[parts[1]]; ok {
			g.json(w, 200, map[string]any{"name": parts[1], "id": "annotated-tag-object", "commit": map[string]string{"sha": c}})
			return
		}
		http.NotFound(w, req)
	case rest == "releases" && req.Method == http.MethodGet:
		limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		var all []map[string]any
		for id := int64(0); id <= g.nextID; id++ {
			if r, ok := g.releases[id]; ok {
				all = append(all, g.view(owner, repo, r))
			}
		}
		lo, hi := (page-1)*limit, page*limit
		if lo > len(all) {
			lo = len(all)
		}
		if hi > len(all) {
			hi = len(all)
		}
		g.json(w, 200, all[lo:hi])
	case rest == "releases" && req.Method == http.MethodPost:
		var in struct {
			Tag    string `json:"tag_name"`
			Target string `json:"target_commitish"`
			Draft  bool   `json:"draft"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		for _, r := range g.releases {
			if r.Tag == in.Tag {
				g.json(w, 409, map[string]string{"message": "release with this tag exists"})
				return
			}
		}
		g.nextID++
		r := &fjFakeRelease{ID: g.nextID, Tag: in.Tag, Target: in.Target, Draft: in.Draft}
		g.releases[r.ID] = r
		g.json(w, 201, g.view(owner, repo, r))
	case len(parts) >= 2 && parts[0] == "releases":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		r, ok := g.releases[id]
		if !ok {
			http.NotFound(w, req)
			return
		}
		switch {
		case len(parts) == 2 && req.Method == http.MethodGet:
			g.json(w, 200, g.view(owner, repo, r))
		case len(parts) == 2 && req.Method == http.MethodPatch:
			var in struct {
				Draft *bool `json:"draft"`
			}
			_ = json.NewDecoder(req.Body).Decode(&in)
			if in.Draft != nil && !*in.Draft {
				r.Draft = false
				if _, ok := g.tags[r.Tag]; !ok {
					g.tags[r.Tag] = r.Target
				}
			}
			g.json(w, 200, g.view(owner, repo, r))
		case len(parts) == 3 && parts[2] == "assets" && req.Method == http.MethodPost:
			file, _, err := req.FormFile("attachment")
			if err != nil {
				g.json(w, 400, map[string]string{"message": err.Error()})
				return
			}
			data, _ := io.ReadAll(file)
			g.nextID++
			a := fjFakeAsset{ID: g.nextID, Name: req.URL.Query().Get("name"), UUID: fmt.Sprintf("uuid-%d", g.nextID)}
			g.files[a.UUID] = data
			r.Assets = append(r.Assets, a)
			g.json(w, 201, map[string]any{"id": a.ID, "name": a.Name})
		case len(parts) == 4 && parts[2] == "assets" && req.Method == http.MethodGet:
			aid, _ := strconv.ParseInt(parts[3], 10, 64)
			for _, a := range r.Assets {
				if a.ID == aid {
					g.json(w, 200, g.assetView(owner, repo, r, a))
					return
				}
			}
			http.NotFound(w, req)
		case len(parts) == 4 && parts[2] == "assets" && req.Method == http.MethodDelete:
			aid, _ := strconv.ParseInt(parts[3], 10, 64)
			for i, a := range r.Assets {
				if a.ID == aid {
					r.Assets = append(r.Assets[:i], r.Assets[i+1:]...)
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			http.NotFound(w, req)
		default:
			http.NotFound(w, req)
		}
	default:
		http.NotFound(w, req)
	}
}

func TestForgejoClient(t *testing.T) {
	commit := strings.Repeat("c", 40)
	g := newFakeForgejo(t, commit)
	fj := g.client()
	ctx := context.Background()
	const repo = "alexcatdad/scratchpad"

	if ok, err := fj.CommitExists(ctx, repo, commit); err != nil || !ok {
		t.Fatalf("CommitExists = %v, %v", ok, err)
	}
	if ok, err := fj.CommitExists(ctx, repo, strings.Repeat("0", 40)); err != nil || ok {
		t.Fatalf("unknown commit = %v, %v", ok, err)
	}
	if c, err := fj.TagCommit(ctx, repo, "v2026.11.05.1"); err != nil || c != "" {
		t.Fatalf("absent tag = %q, %v", c, err)
	}
	rel, err := fj.CreateDraft(ctx, repo, "v2026.11.05.1", commit, "body")
	if err != nil || !rel.Draft || rel.Target != commit {
		t.Fatalf("CreateDraft = %+v, %v", rel, err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "app.zip")
	if err := os.WriteFile(p, []byte("zip bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fj.UploadAsset(ctx, repo, rel, p); err != nil {
		t.Fatal(err)
	}
	if err := fj.UploadAsset(ctx, repo, rel, p); err == nil || !strings.Contains(err.Error(), "already has an asset") {
		t.Fatalf("duplicate upload: %v", err)
	}
	got, err := fj.GetRelease(ctx, repo, rel.ID)
	want, _, _ := hashFile(p)
	if err != nil || len(got.Assets) != 1 || got.Assets[0].SHA256() != want || got.Assets[0].State != "uploaded" {
		t.Fatalf("GetRelease = %+v, %v", got, err)
	}
	if found, err := fj.FindRelease(ctx, repo, "v2026.11.05.1"); err != nil || found == nil || found.ID != rel.ID {
		t.Fatalf("FindRelease (draft) = %+v, %v", found, err)
	}
	if err := fj.Publish(ctx, repo, rel.ID); err != nil {
		t.Fatal(err)
	}
	if c, err := fj.TagCommit(ctx, repo, "v2026.11.05.1"); err != nil || c != commit {
		t.Fatalf("tag after publish = %q, %v", c, err)
	}
	if err := fj.UploadAsset(ctx, repo, rel, p); err == nil || !strings.Contains(err.Error(), "not a draft") {
		t.Fatalf("upload after publish: %v", err)
	}
	pub, err := fj.GetRelease(ctx, repo, rel.ID)
	if err != nil || pub.Draft || pub.Assets[0].SHA256() != want ||
		pub.Assets[0].URL != g.srv.URL+"/alexcatdad/scratchpad/releases/download/v2026.11.05.1/app.zip" {
		t.Fatalf("published = %+v, %v", pub, err)
	}
	if r, err := fj.GetRelease(ctx, repo, 9999); err != nil || r != nil {
		t.Fatalf("missing release = %+v, %v", r, err)
	}
	if err := fj.DeleteAsset(ctx, repo, rel.ID, 424242); err == nil {
		t.Fatal("deleting an unknown asset succeeded")
	}
}

func TestForgejoNeverLeaksToken(t *testing.T) {
	g := newFakeForgejo(t)
	fj := g.client()
	ctx := context.Background()
	// The token is sent only to the configured origin.
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request with Authorization %q reached another origin", r.Header.Get("Authorization"))
	}))
	defer other.Close()
	if _, err := fj.download(ctx, other.URL+"/evil"); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("cross-origin download: %v", err)
	}
	// Errors carry the status and message, never the token.
	g.faults["POST /api/vN/repos/o/r/releases"] = 1
	_, err := fj.CreateDraft(ctx, "o/r", "v2026.11.05.1", strings.Repeat("c", 40), "")
	if err == nil || strings.Contains(err.Error(), fakeForgejoToken) || !strings.Contains(err.Error(), "502") {
		t.Fatalf("error = %v", err)
	}
	bad := &Forgejo{BaseURL: g.srv.URL, HTTP: g.srv.Client(), Token: func() (string, error) { return "wrong-token-value", nil }}
	if _, err := bad.GetRelease(ctx, "o/r", 1); err == nil || strings.Contains(err.Error(), "wrong-token-value") {
		t.Fatalf("unauthorized error = %v", err)
	}
}

func TestForgejoTokenLookup(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys.json")
	t.Setenv("RELTOOL_FJ_KEYS", keys)
	t.Setenv("FORGEJO_TOKEN", "")
	t.Setenv("PATH", t.TempDir()) // no `security`: Keychain lookup finds nothing

	if _, err := ForgejoToken("https://forgejo.example.net"); err == nil ||
		!strings.Contains(err.Error(), "fj -H forgejo.example.net auth add-key") {
		t.Fatalf("no token: %v", err)
	}
	if err := os.WriteFile(keys, []byte(`{"hosts":{"forgejo.example.net":{"type":"Application","token":"from-fj"}},"aliases":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := ForgejoToken("https://forgejo.example.net"); err != nil || tok != "from-fj" {
		t.Fatalf("fj token = %q, %v", tok, err)
	}
	if _, err := ForgejoToken("https://other.example.net"); err == nil {
		t.Fatal("fj token for another host used")
	}
	t.Setenv("FORGEJO_TOKEN", "from-env")
	if tok, err := ForgejoToken("https://forgejo.example.net"); err != nil || tok != "from-env" {
		t.Fatalf("env token = %q, %v", tok, err)
	}
	t.Setenv("FORGEJO_TOKEN", "")
	if err := os.WriteFile(keys, []byte(`{"hosts":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ForgejoToken("https://forgejo.example.net"); err == nil || strings.Contains(err.Error(), "from-fj") {
		t.Fatalf("corrupt keys: %v", err)
	}
}

func forgejoFixture(t *testing.T) (*fixture, *fakeForgejo, *tapFixture) {
	t.Helper()
	f, _, tf := publishFixture(t)
	head := run(t, f.repo, "git", "rev-parse", "HEAD")
	g := newFakeForgejo(t, head)
	f.runner.Forge = g.client()
	f.runner.App.Host = &contract.Host{Kind: "forgejo", URL: g.srv.URL}
	return f, g, tf
}

func TestRunPublishesToForgejo(t *testing.T) {
	f, g, tf := forgejoFixture(t)
	ctx := context.Background()
	m, err := f.runner.Run(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "done" || m.Release.Draft || len(m.Release.Assets) != 4 {
		t.Fatalf("manifest: state=%s release=%+v", m.State, m.Release)
	}
	if g.tags["v2026.10.24.1"] != m.Source.Commit {
		t.Fatal("tag does not point to the source commit")
	}
	for _, a := range m.Release.Assets {
		if !strings.HasPrefix(a.URL, g.srv.URL+"/example-org/fixture/releases/download/v2026.10.24.1/") {
			t.Fatalf("asset URL %s", a.URL)
		}
	}
	// Nothing touches assets once the release is published.
	published := false
	for _, c := range g.calls {
		if strings.HasPrefix(c, "PATCH ") {
			published = true
		} else if published && (strings.HasPrefix(c, "POST ") || strings.HasPrefix(c, "DELETE ")) {
			t.Fatalf("%s after publish", c)
		}
	}
	// The tap document carries the Forgejo host and download URLs.
	data, err := os.ReadFile(filepath.Join(f.runner.runDir(m.Version), "tap-update-formula-fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	var u contract.TapUpdate
	if err := json.Unmarshal(data, &u); err != nil {
		t.Fatal(err)
	}
	if u.Host != g.srv.URL || len(u.Assets) == 0 {
		t.Fatalf("tap update = %+v", u)
	}
	for _, a := range u.Assets {
		if !strings.HasPrefix(a.URL, g.srv.URL+"/example-org/fixture/releases/download/v2026.10.24.1/fixture-") {
			t.Fatalf("tap asset URL %s", a.URL)
		}
	}
	if !strings.Contains(tf.formula(t), `version "2026.10.24.1"`) {
		t.Fatal("tap not updated")
	}
}

func TestForgejoUncertainPublishIsReconciled(t *testing.T) {
	f, g, _ := forgejoFixture(t)
	ctx := context.Background()
	// A gateway error on the first publish (not applied by Forgejo) stops
	// the run; resume publishes without re-creating the draft or assets.
	g.faults["PATCH /api/vN/repos/example-org/fixture/releases/N"] = 1
	if _, err := f.runner.Run(ctx, "HEAD"); err == nil {
		t.Fatal("publish fault not reported")
	}
	m, err := f.runner.Resume(ctx)
	if err != nil || m.State != "done" {
		t.Fatalf("resume = %+v, %v", m, err)
	}
	if g.count("POST /api/v1/repos/example-org/fixture/releases") != 1+4 { // one draft, four assets
		t.Fatalf("calls = %v", g.calls)
	}
}

func TestForgejoTagCollision(t *testing.T) {
	f, g, _ := forgejoFixture(t)
	g.tags["v2026.10.24.1"] = strings.Repeat("f", 40)
	_, err := f.runner.Run(context.Background(), "HEAD")
	if err == nil || !strings.Contains(err.Error(), "already points to") {
		t.Fatalf("got %v", err)
	}
	if g.count("POST /api/v1/repos/example-org/fixture/releases") != 0 {
		t.Fatal("draft created over a colliding tag")
	}
}

func TestForgejoRequiresPushedCommit(t *testing.T) {
	f, g, _ := forgejoFixture(t)
	g.commits = map[string]bool{}
	_, err := f.runner.Run(context.Background(), "HEAD")
	if err == nil || !strings.Contains(err.Error(), "is not on "+g.srv.URL) {
		t.Fatalf("got %v", err)
	}
}

// The full pipeline verifies drafts before the tag exists and does not
// depend on the URLs Forgejo builds from ROOT_URL.
func TestRunPublishesToForgejoDespiteRootURLMismatch(t *testing.T) {
	f, g, _ := forgejoFixture(t)
	g.root = "https://forgejo.invalid/"
	f.runner.Forge.(*Forgejo).BaseURL = g.srv.URL + "/"
	m, err := f.runner.Run(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "done" || m.Release.Draft || len(m.Release.Assets) != 4 {
		t.Fatalf("manifest: state=%s release=%+v", m.State, m.Release)
	}
	if g.count("GET /example-org/fixture/releases/download/") != 0 || g.count("GET /attachments/") == 0 {
		t.Fatalf("calls = %v", g.calls)
	}
}
