//go:build unix

package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Forgejo implements Forge with a Forgejo instance's REST API (/api/v1).
//
// Forgejo has no immutable releases and reports no asset digests, so this
// client downloads every asset it lists and hashes it itself, and the
// publication pipeline never edits, uploads or deletes assets once a
// release is published. A release is created as a draft, assets are
// uploaded and verified, then the draft is published, which creates the tag
// at the target commit.
//
// The API token is looked up once (see ForgejoToken) and is only ever sent
// to BaseURL; it never appears in errors or logs.
type Forgejo struct {
	BaseURL string // https origin, no trailing slash
	HTTP    *http.Client
	// Token returns the API token; default ForgejoToken for BaseURL's host.
	Token func() (string, error)

	once sync.Once
	tok  string
	err  error
}

// NewForgejo returns a client for the Forgejo instance at baseURL.
func NewForgejo(baseURL string) *Forgejo {
	return &Forgejo{BaseURL: strings.TrimSuffix(baseURL, "/")}
}

// base is BaseURL without a trailing slash, however it was set.
func (f *Forgejo) base() string { return strings.TrimRight(f.BaseURL, "/") }

func (f *Forgejo) token() (string, error) {
	f.once.Do(func() {
		get := f.Token
		if get == nil {
			get = func() (string, error) { return ForgejoToken(f.BaseURL) }
		}
		f.tok, f.err = get()
		if f.err == nil && f.tok == "" {
			f.err = errors.New("empty Forgejo token")
		}
	})
	return f.tok, f.err
}

// client returns the HTTP client with reltool's redirect policy, which
// replaces any CheckRedirect the configured client has.
func (f *Forgejo) client() *http.Client {
	c := &http.Client{Timeout: 10 * time.Minute}
	if f.HTTP != nil {
		cp := *f.HTTP
		c = &cp
	}
	c.CheckRedirect = f.checkRedirect
	return c
}

// maxRedirects matches net/http's default limit.
const maxRedirects = 10

// checkRedirect keeps the token on BaseURL's exact origin. Go's own policy
// keeps Authorization for the same host on another port and across an
// https→http downgrade, so it is not relied on:
//
//   - a same-origin redirect (scheme, host and port) keeps the token;
//   - any other redirect is followed without Authorization, so attachment
//     downloads served from object storage (SERVE_DIRECT) still work;
//   - a redirect off https is refused outright.
func (f *Forgejo) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if f.sameOrigin(req.URL.String()) {
		return nil
	}
	req.Header.Del("Authorization")
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("refusing a redirect from %s to non-https %s", redact(via[len(via)-1].URL.String()), redact(req.URL.String()))
	}
	return nil
}

// origin is scheme://host:port with the port made explicit, so
// https://h and https://h:443 compare equal.
func origin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", false
		}
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port, true
}

// sameOrigin reports whether u is on BaseURL's origin, the only place the
// token may be sent.
func (f *Forgejo) sameOrigin(u string) bool {
	a, ok1 := origin(u)
	b, ok2 := origin(f.base())
	return ok1 && ok2 && a == b
}

func (f *Forgejo) send(ctx context.Context, method, rawURL string, body io.Reader, contentType string) (*http.Response, error) {
	if !f.sameOrigin(rawURL) {
		return nil, fmt.Errorf("refusing to send the Forgejo token to %s", rawURL)
	}
	tok, err := f.token()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// checkRedirect drops the token on any redirect off BaseURL's origin.
	resp, err := f.client().Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return nil, fmt.Errorf("%s %s: %w", method, redact(rawURL), uerr.Err)
		}
		return nil, err
	}
	return resp, nil
}

func redact(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i]
	}
	return u
}

// api calls /api/v1/<path>. A 404 is errNotFound. out may be nil.
func (f *Forgejo) api(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	resp, err := f.send(ctx, method, f.base()+"/api/v1/"+path, body, ct)
	if err != nil {
		return err
	}
	return decodeResponse(resp, method, path, out)
}

func decodeResponse(resp *http.Response, method, path string, out any) error {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return errNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("forgejo %s %s: %s: %s", method, redact(path), resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func repoPath(repo string) string {
	owner, name, _ := strings.Cut(repo, "/")
	return "repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

func (f *Forgejo) CommitExists(ctx context.Context, repo, sha string) (bool, error) {
	err := f.api(ctx, http.MethodGet, repoPath(repo)+"/git/commits/"+url.PathEscape(sha)+"?stat=false&verification=false&files=false", nil, nil)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	// Forgejo answers 422 for a malformed or unknown object id.
	if err != nil && strings.Contains(err.Error(), "422") {
		return false, nil
	}
	return err == nil, err
}

// TagCommit returns the commit a tag points to; annotated tags are peeled
// by the API (commit.sha is always the commit).
func (f *Forgejo) TagCommit(ctx context.Context, repo, tag string) (string, error) {
	var t struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	err := f.api(ctx, http.MethodGet, repoPath(repo)+"/tags/"+url.PathEscape(tag), nil, &t)
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	return t.Commit.SHA, err
}

type fjAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	UUID string `json:"uuid"`
	URL  string `json:"browser_download_url"`
}

type fjRelease struct {
	ID      int64     `json:"id"`
	TagName string    `json:"tag_name"`
	Target  string    `json:"target_commitish"`
	Draft   bool      `json:"draft"`
	URL     string    `json:"html_url"`
	Assets  []fjAsset `json:"assets"`
}

// release converts a Forgejo release, downloading and hashing each asset so
// verification compares real content.
func (f *Forgejo) release(ctx context.Context, repo string, r *fjRelease) (*GHRelease, error) {
	out := &GHRelease{ID: r.ID, TagName: r.TagName, Target: r.Target, Draft: r.Draft, URL: r.URL, Assets: []GHAsset{}}
	for _, a := range r.Assets {
		sum, err := f.hashAsset(ctx, repo, r.ID, a.ID)
		if err != nil {
			return nil, fmt.Errorf("hash asset %s: %w", a.Name, err)
		}
		out.Assets = append(out.Assets, GHAsset{ID: a.ID, Name: a.Name, Size: a.Size, Digest: "sha256:" + sum, State: "uploaded", URL: a.URL})
	}
	return out, nil
}

// hashAsset looks the asset up through the API asset endpoint and hashes
// its content, downloaded from BaseURL by attachment UUID. That path works
// for a draft before its tag exists and does not depend on the URLs
// Forgejo builds from its ROOT_URL, which may differ from BaseURL (a
// trailing slash, another spelling of the host). Only an asset with no
// UUID falls back to its reported download URL, which must be on BaseURL's
// origin.
func (f *Forgejo) hashAsset(ctx context.Context, repo string, releaseID, assetID int64) (string, error) {
	var a fjAsset
	if err := f.api(ctx, http.MethodGet, repoPath(repo)+"/releases/"+strconv.FormatInt(releaseID, 10)+"/assets/"+strconv.FormatInt(assetID, 10), nil, &a); err != nil {
		return "", err
	}
	if a.ID != assetID {
		return "", fmt.Errorf("asset endpoint returned asset %d, want %d", a.ID, assetID)
	}
	u := a.URL
	if a.UUID != "" {
		u = f.base() + "/attachments/" + url.PathEscape(a.UUID)
	}
	if u == "" {
		return "", errors.New("asset has neither a UUID nor a download URL")
	}
	return f.download(ctx, u)
}

// download hashes the content at u, which must be on BaseURL's origin.
func (f *Forgejo) download(ctx context.Context, u string) (string, error) {
	resp, err := f.send(ctx, http.MethodGet, u, nil, "")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download: %s", resp.Status)
	}
	h := sha256.New()
	if _, err := io.Copy(h, resp.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FindRelease lists releases (drafts included for users with write access)
// because drafts are not addressable by tag.
func (f *Forgejo) FindRelease(ctx context.Context, repo, tag string) (*GHRelease, error) {
	const limit = 50
	var found *fjRelease
	for page := 1; ; page++ {
		var rels []fjRelease
		if err := f.api(ctx, http.MethodGet, repoPath(repo)+"/releases?limit="+strconv.Itoa(limit)+"&page="+strconv.Itoa(page), nil, &rels); err != nil {
			return nil, err
		}
		for i := range rels {
			if rels[i].TagName != tag {
				continue
			}
			if found != nil {
				return nil, fmt.Errorf("more than one release uses tag %s", tag)
			}
			found = &rels[i]
		}
		if len(rels) < limit {
			break
		}
	}
	if found == nil {
		return nil, nil
	}
	return f.release(ctx, repo, found)
}

func (f *Forgejo) GetRelease(ctx context.Context, repo string, id int64) (*GHRelease, error) {
	var r fjRelease
	err := f.api(ctx, http.MethodGet, repoPath(repo)+"/releases/"+strconv.FormatInt(id, 10), nil, &r)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return f.release(ctx, repo, &r)
}

func (f *Forgejo) CreateDraft(ctx context.Context, repo, tag, commit, body string) (*GHRelease, error) {
	in := map[string]any{
		"tag_name": tag, "target_commitish": commit, "name": tag, "body": body,
		"draft": true, "prerelease": false,
	}
	var r fjRelease
	if err := f.api(ctx, http.MethodPost, repoPath(repo)+"/releases", in, &r); err != nil {
		return nil, err
	}
	return &GHRelease{ID: r.ID, TagName: r.TagName, Target: r.Target, Draft: r.Draft, URL: r.URL, Assets: []GHAsset{}}, nil
}

// UploadAsset uploads to a draft release. Forgejo accepts duplicate names,
// so an existing asset of the same name is refused here, matching gh
// without --clobber.
func (f *Forgejo) UploadAsset(ctx context.Context, repo string, rel *GHRelease, path string) error {
	name := filepath.Base(path)
	var cur fjRelease
	if err := f.api(ctx, http.MethodGet, repoPath(repo)+"/releases/"+strconv.FormatInt(rel.ID, 10), nil, &cur); err != nil {
		return err
	}
	if !cur.Draft {
		return fmt.Errorf("release %d is not a draft; refusing to upload %s", rel.ID, name)
	}
	for _, a := range cur.Assets {
		if a.Name == name {
			return fmt.Errorf("release %d already has an asset named %s", rel.ID, name)
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("attachment", name)
		if err == nil {
			_, err = io.Copy(part, file)
		}
		if err == nil {
			err = mw.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	u := f.base() + "/api/v1/" + repoPath(repo) + "/releases/" + strconv.FormatInt(rel.ID, 10) + "/assets?name=" + url.QueryEscape(name)
	resp, err := f.send(ctx, http.MethodPost, u, pr, mw.FormDataContentType())
	if err != nil {
		_ = pr.CloseWithError(err)
		return err
	}
	return decodeResponse(resp, http.MethodPost, "releases/assets", nil)
}

func (f *Forgejo) DeleteAsset(ctx context.Context, repo string, releaseID, id int64) error {
	return f.api(ctx, http.MethodDelete, repoPath(repo)+"/releases/"+strconv.FormatInt(releaseID, 10)+"/assets/"+strconv.FormatInt(id, 10), nil, nil)
}

// Publish turns the draft into a release; Forgejo creates the tag at
// target_commitish if it does not exist.
func (f *Forgejo) Publish(ctx context.Context, repo string, id int64) error {
	return f.api(ctx, http.MethodPatch, repoPath(repo)+"/releases/"+strconv.FormatInt(id, 10), map[string]any{"draft": false}, nil)
}

// ForgejoTokenKeychainService is the macOS Keychain service name holding a
// Forgejo token, with the instance host name as the account.
const ForgejoTokenKeychainService = "release-tools-forgejo"

// ForgejoToken finds an API token for the Forgejo instance at baseURL, in
// order:
//
//  1. the FORGEJO_TOKEN environment variable;
//  2. the token the fj (forgejo-cli) CLI stored for that host with
//     `fj -H <host> auth add-key` or `fj auth login`, in its keys.json;
//  3. on macOS, the Keychain generic password with service
//     "release-tools-forgejo" and account <host>.
//
// The token itself is never printed or included in an error.
func ForgejoToken(baseURL string) (string, error) {
	if t := strings.TrimSpace(os.Getenv("FORGEJO_TOKEN")); t != "" {
		return t, nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid Forgejo URL %q", baseURL)
	}
	host := u.Host
	if t, err := fjToken(host); err != nil {
		return "", err
	} else if t != "" {
		return t, nil
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("security", "find-generic-password", "-s", ForgejoTokenKeychainService, "-a", host, "-w").Output()
		if err == nil {
			if t := strings.TrimSpace(string(out)); t != "" {
				return t, nil
			}
		}
	}
	return "", fmt.Errorf("no Forgejo token for %s: set FORGEJO_TOKEN, run `fj -H %s auth add-key <user>`, or add a Keychain item (service %q, account %q)",
		host, host, ForgejoTokenKeychainService, host)
}

// fjKeysPath is where forgejo-cli keeps its credentials.
func fjKeysPath() string {
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support", "forgejo-cli.forgejo-cli", "keys.json")
		}
		return ""
	}
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "forgejo-cli", "keys.json")
}

func fjToken(host string) (string, error) {
	p := os.Getenv("RELTOOL_FJ_KEYS") // tests
	if p == "" {
		p = fjKeysPath()
	}
	if p == "" {
		return "", nil
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read fj credentials: %w", err)
	}
	var keys struct {
		Hosts map[string]struct {
			Token string `json:"token"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(data, &keys); err != nil {
		return "", fmt.Errorf("parse fj credentials %s: invalid JSON", p)
	}
	return strings.TrimSpace(keys.Hosts[host].Token), nil
}
