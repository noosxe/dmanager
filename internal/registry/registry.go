// Package registry resolves which image a multi-platform tag points to for one
// platform, using the registry's HTTP API.
//
// The Docker daemon's distribution endpoint only reports the digest of a tag's
// index (manifest list). That digest changes whenever any platform entry or
// attestation in the index changes, even when the image for this host's
// platform is byte-identical. Resolve follows the index to that platform's
// manifest and returns its config digest, which is the image ID on Docker's
// classic image store, so the caller can tell the two cases apart.
//
// Only HTTPS is used. Credentials are sent to the registry itself (basic
// challenge) or to the token realm named in the registry's own bearer
// challenge, which must be an HTTPS URL; they are never logged.
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	schemeHTTPS = "https"
	archARM64   = "arm64"

	// maxManifestBytes bounds every manifest, index and token response.
	maxManifestBytes = 4 << 20
	requestTimeout   = 15 * time.Second
	maxCacheEntries  = 1024
	// failureTTL keeps a failed resolution from being retried on every check
	// of every container that shares the image.
	failureTTL = 10 * time.Minute

	dockerHubHost     = "registry-1.docker.io"
	mediaTypeOCIIndex = "application/vnd.oci.image.index.v1+json"
	mediaTypeDockerML = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaTypeOCIMan   = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeDockerM  = "application/vnd.docker.distribution.manifest.v2+json"
	acceptHeader      = mediaTypeOCIIndex + ", " + mediaTypeDockerML + ", " + mediaTypeOCIMan + ", " + mediaTypeDockerM
)

// IsIndexMediaType reports whether the media type names an index (manifest
// list), as opposed to a single-platform manifest.
func IsIndexMediaType(mt string) bool {
	return mt == mediaTypeOCIIndex || mt == mediaTypeDockerML
}

// Credentials are registry credentials from the configuration.
type Credentials struct {
	Username string
	Password string
}

// Platform identifies the platform of a local image.
type Platform struct {
	OS           string
	Architecture string
	Variant      string
}

func (p Platform) normalized() Platform {
	p.OS = strings.ToLower(p.OS)
	p.Architecture = strings.ToLower(p.Architecture)
	p.Variant = strings.ToLower(p.Variant)
	if p.Variant == "" && p.Architecture == archARM64 {
		p.Variant = "v8"
	}
	return p
}

// Same reports whether two platforms are the same after normalisation
// (case, and arm64 without a variant being v8).
func (p Platform) Same(o Platform) bool { return p.normalized() == o.normalized() }

// Resolution is the platform manifest an index entry points to.
type Resolution struct {
	// ManifestDigest is the digest of the platform's image manifest.
	ManifestDigest string
	// ConfigDigest is the digest of that manifest's image config.
	ConfigDigest string
}

// Client fetches manifests. The zero value is not usable; use New.
type Client struct {
	http *http.Client

	mu    sync.Mutex
	cache map[cacheKey]cacheEntry
	now   func() time.Time
}

type cacheKey struct {
	host, repo, index string
	platform          Platform
}

type cacheEntry struct {
	res     Resolution
	err     error
	expires time.Time // zero for successes, which never expire
}

// New returns a Client. httpClient may be nil.
func New(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	hc := *httpClient
	hc.Timeout = requestTimeout
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != schemeHTTPS {
			return errors.New("refusing redirect to a non-https URL")
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		// Go keeps Authorization for subdomains of the original host;
		// credentials and tokens stay with the host they were issued for.
		if req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
		}
		return nil
	}
	return &Client{http: &hc, cache: map[cacheKey]cacheEntry{}, now: time.Now}
}

// Resolve returns the platform manifest that index digest indexDigest of the
// repository in imageRef lists for platform p. The result is cached: an index
// is immutable, so a success is kept for the process lifetime and a failure
// for failureTTL. creds may be nil.
func (c *Client) Resolve(ctx context.Context, imageRef, indexDigest string, p Platform, creds *Credentials) (Resolution, error) {
	host, repo, err := parseRef(imageRef)
	if err != nil {
		return Resolution{}, err
	}
	if !validDigest(indexDigest) {
		return Resolution{}, fmt.Errorf("invalid index digest %q", indexDigest)
	}
	p = p.normalized()
	if p.OS == "" || p.Architecture == "" {
		return Resolution{}, errors.New("local image platform unknown")
	}
	key := cacheKey{host: host, repo: repo, index: indexDigest, platform: p}

	c.mu.Lock()
	if e, ok := c.cache[key]; ok {
		if e.expires.IsZero() || c.now().Before(e.expires) {
			c.mu.Unlock()
			return e.res, e.err
		}
		delete(c.cache, key)
	}
	c.mu.Unlock()

	res, err := c.resolve(ctx, host, repo, indexDigest, p, creds)
	// A cancelled caller says nothing about the registry.
	if err != nil && ctx.Err() != nil {
		return Resolution{}, err
	}

	c.mu.Lock()
	if len(c.cache) >= maxCacheEntries {
		c.cache = map[cacheKey]cacheEntry{}
	}
	e := cacheEntry{res: res, err: err}
	if err != nil {
		e.expires = c.now().Add(failureTTL)
	}
	c.cache[key] = e
	c.mu.Unlock()
	return res, err
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	} `json:"platform"`
}

type manifestDoc struct {
	MediaType string       `json:"mediaType"`
	Config    *descriptor  `json:"config"`
	Manifests []descriptor `json:"manifests"`
}

func (c *Client) resolve(ctx context.Context, host, repo, indexDigest string, p Platform, creds *Credentials) (Resolution, error) {
	f := &fetcher{c: c, host: host, repo: repo, creds: creds}

	idx, err := f.manifest(ctx, indexDigest)
	if err != nil {
		return Resolution{}, fmt.Errorf("fetch index: %w", err)
	}
	if !IsIndexMediaType(idx.MediaType) && len(idx.Manifests) == 0 {
		return Resolution{}, errors.New("digest is not an index")
	}

	var found *descriptor
	for i := range idx.Manifests {
		m := &idx.Manifests[i]
		if m.Platform == nil {
			continue
		}
		mp := Platform{OS: m.Platform.OS, Architecture: m.Platform.Architecture, Variant: m.Platform.Variant}.normalized()
		// Attestations and other non-image entries are listed as unknown/unknown.
		if mp.OS == "unknown" || mp.Architecture == "unknown" {
			continue
		}
		if mp == p {
			found = m
			break
		}
	}
	if found == nil {
		return Resolution{}, fmt.Errorf("index has no entry for %s/%s%s", p.OS, p.Architecture, variantSuffix(p.Variant))
	}
	if !validDigest(found.Digest) {
		return Resolution{}, errors.New("index entry has an invalid digest")
	}

	man, err := f.manifest(ctx, found.Digest)
	if err != nil {
		return Resolution{}, fmt.Errorf("fetch platform manifest: %w", err)
	}
	if man.Config == nil || !validDigest(man.Config.Digest) {
		return Resolution{}, errors.New("platform manifest has no config digest")
	}
	return Resolution{ManifestDigest: found.Digest, ConfigDigest: man.Config.Digest}, nil
}

func variantSuffix(v string) string {
	if v == "" {
		return ""
	}
	return "/" + v
}

// fetcher performs authenticated manifest GETs against one repository,
// reusing the bearer token obtained for the first request.
type fetcher struct {
	c     *Client
	host  string
	repo  string
	creds *Credentials
	// auth is the Authorization header value to send, once known.
	auth string
}

// manifest GETs the manifest with the given digest, verifies its content
// hash, and decodes it.
func (f *fetcher) manifest(ctx context.Context, digest string) (*manifestDoc, error) {
	u := (&url.URL{Scheme: schemeHTTPS, Host: f.host, Path: "/v2/" + f.repo + "/manifests/" + digest}).String()

	resp, err := f.get(ctx, u, f.auth, acceptHeader)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && f.auth == "" {
		challenge := resp.Header.Get("Www-Authenticate")
		answeredBy := resp.Request.URL.Host
		_ = resp.Body.Close()
		// A challenge from another host (the request was redirected) is not
		// the registry's: never act on it.
		if answeredBy != f.host {
			return nil, errors.New("authentication challenge came from a host other than the registry")
		}
		auth, authErr := f.authorize(ctx, challenge)
		if authErr != nil {
			return nil, authErr
		}
		f.auth = auth
		if resp, err = f.get(ctx, u, f.auth, acceptHeader); err != nil {
			return nil, err
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry returned status %d", resp.StatusCode)
	}
	body, err := readLimited(resp.Body)
	if err != nil {
		return nil, err
	}
	if err := verifyDigest(digest, body); err != nil {
		return nil, err
	}
	var doc manifestDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	return &doc, nil
}

func (f *fetcher) get(ctx context.Context, rawURL, auth, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	return f.c.http.Do(req)
}

// authorize turns a WWW-Authenticate challenge into an Authorization value.
func (f *fetcher) authorize(ctx context.Context, challenge string) (string, error) {
	scheme, params := parseChallenge(challenge)
	switch scheme {
	case "basic":
		if f.creds == nil {
			return "", errors.New("registry requires credentials")
		}
		return basicAuth(f.creds), nil
	case "bearer":
		return f.bearer(ctx, params)
	default:
		return "", errors.New("unsupported authentication challenge")
	}
}

func (f *fetcher) bearer(ctx context.Context, params map[string]string) (string, error) {
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != schemeHTTPS || realm.Host == "" || realm.User != nil {
		return "", errors.New("token realm must be an https URL")
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + f.repo + ":pull"
	}
	q.Set("scope", scope)
	realm.RawQuery = q.Encode()

	auth := ""
	if f.creds != nil {
		auth = basicAuth(f.creds)
	}
	resp, err := f.get(ctx, realm.String(), auth, "application/json")
	if err != nil {
		return "", fmt.Errorf("token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token request returned status %d", resp.StatusCode)
	}
	body, err := readLimited(resp.Body)
	if err != nil {
		return "", err
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", errors.New("decode token response")
	}
	t := tok.Token
	if t == "" {
		t = tok.AccessToken
	}
	if t == "" {
		return "", errors.New("token response has no token")
	}
	return "Bearer " + t, nil
}

func basicAuth(c *Credentials) string {
	return "Basic " + base64Std(c.Username+":"+c.Password)
}

func readLimited(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxManifestBytes {
		return nil, errors.New("response too large")
	}
	return body, nil
}

// verifyDigest checks that body hashes to digest. Only sha256 is verified; any
// other algorithm is rejected so an unchecked document is never trusted.
func verifyDigest(digest string, body []byte) error {
	hexPart, ok := strings.CutPrefix(digest, "sha256:")
	if !ok {
		return errors.New("unsupported digest algorithm")
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != hexPart {
		return errors.New("manifest content does not match its digest")
	}
	return nil
}

func validDigest(d string) bool {
	h, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

// parseRef extracts the registry host and repository path from an image
// reference such as "redis:8" or "ghcr.io/org/app:1".
func parseRef(ref string) (host, repo string, err error) {
	ref, _, _ = strings.Cut(ref, "@")
	parts := strings.Split(ref, "/")
	host = "docker.io"
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		host, parts = parts[0], parts[1:]
	}
	last := len(parts) - 1
	parts[last], _, _ = strings.Cut(parts[last], ":")
	repo = strings.Join(parts, "/")
	if repo == "" || strings.Contains(repo, "..") || strings.ContainsAny(repo, "?#\\ ") {
		return "", "", fmt.Errorf("invalid image reference %q", ref)
	}
	switch host {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		host = dockerHubHost
		if !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
	}
	return host, repo, nil
}
