package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

type fakeRegistry struct {
	srv       *httptest.Server
	host      string
	requests  atomic.Int32
	tokenReqs atomic.Int32
	docs      map[string][]byte // digest -> body
	mu        sync.Mutex
	bearer    bool
	realm     string // override for the bearer realm
	fail      bool
	lastAuth  []string
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{docs: map[string][]byte{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.host = strings.TrimPrefix(f.srv.URL, "https://")
	return f
}

func (f *fakeRegistry) add(body string) string {
	d := digestOf([]byte(body))
	f.docs[d] = []byte(body)
	return d
}

func (f *fakeRegistry) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		f.tokenReqs.Add(1)
		f.mu.Lock()
		f.lastAuth = append(f.lastAuth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"token":"tok"}`))
		return
	}
	f.requests.Add(1)
	if f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if f.bearer && r.Header.Get("Authorization") != "Bearer tok" {
		realm := f.realm
		if realm == "" {
			realm = f.srv.URL + "/token"
		}
		w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="reg"`, realm))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	const prefix = "/v2/app/manifests/"
	body, ok := f.docs[strings.TrimPrefix(r.URL.Path, prefix)]
	if !strings.HasPrefix(r.URL.Path, prefix) || !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = w.Write(body)
}

func (f *fakeRegistry) client() *Client { return New(f.srv.Client()) }
func (f *fakeRegistry) ref() string     { return f.host + "/app:1" }

const (
	libRedis = "library/redis"
	osLinux  = "linux"
	archARM  = "arm"
)

const (
	cfgArm = "sha256:" + "aa00000000000000000000000000000000000000000000000000000000000001"
	cfgAmd = "sha256:" + "bb00000000000000000000000000000000000000000000000000000000000002"
)

// seedIndex registers an index with arm64, amd64 and an attestation entry,
// and returns the index digest and the arm64 manifest digest.
func seedIndex(f *fakeRegistry, armVariant string) (index, armManifest string) {
	armManifest = f.add(fmt.Sprintf(`{"config":{"digest":%q}}`, cfgArm))
	amdManifest := f.add(fmt.Sprintf(`{"config":{"digest":%q}}`, cfgAmd))
	att := f.add(`{"config":{"digest":"sha256:cc00000000000000000000000000000000000000000000000000000000000003"}}`)
	index = f.add(fmt.Sprintf(`{"mediaType":%q,"manifests":[
		{"digest":%q,"platform":{"os":"linux","architecture":"amd64"}},
		{"digest":%q,"platform":{"os":"unknown","architecture":"unknown"}},
		{"digest":%q,"platform":{"os":"linux","architecture":"arm64","variant":%q}}]}`,
		mediaTypeOCIIndex, amdManifest, att, armManifest, armVariant))
	return index, armManifest
}

func TestResolvePicksPlatformManifest(t *testing.T) {
	f := newFakeRegistry(t)
	index, armManifest := seedIndex(f, "v8")

	// An arm64 image with an empty variant is v8.
	got, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.ConfigDigest != cfgArm || got.ManifestDigest != armManifest {
		t.Errorf("got %+v", got)
	}

	got, err = f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: "amd64"}, nil)
	if err != nil || got.ConfigDigest != cfgAmd {
		t.Errorf("amd64: %+v, %v", got, err)
	}
}

func TestResolveIndexEntryWithoutVariantMatchesArm64(t *testing.T) {
	f := newFakeRegistry(t)
	index, _ := seedIndex(f, "")
	got, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64, Variant: "v8"}, nil)
	if err != nil || got.ConfigDigest != cfgArm {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestResolveNoMatchingPlatform(t *testing.T) {
	f := newFakeRegistry(t)
	index, _ := seedIndex(f, "v8")
	for _, p := range []Platform{
		{OS: osLinux, Architecture: "riscv64"},
		{OS: osLinux, Architecture: archARM64, Variant: "v7"},
		{OS: "unknown", Architecture: "unknown"},
		{},
	} {
		if _, err := f.client().Resolve(context.Background(), f.ref(), index, p, nil); err == nil {
			t.Errorf("platform %+v: expected error", p)
		}
	}
}

func TestResolveCachesSuccess(t *testing.T) {
	f := newFakeRegistry(t)
	index, _ := seedIndex(f, "v8")
	c := f.client()
	p := Platform{OS: osLinux, Architecture: archARM64}

	if _, err := c.Resolve(context.Background(), f.ref(), index, p, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.requests.Load(); got != 2 {
		t.Fatalf("first resolution: %d manifest requests, want 2", got)
	}
	// A different tag of the same repository and index digest hits the cache.
	if _, err := c.Resolve(context.Background(), f.host+"/app:other", index, p, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.requests.Load(); got != 2 {
		t.Errorf("cache miss: %d manifest requests after second resolve", got)
	}
}

func TestResolveFailureCachedBriefly(t *testing.T) {
	f := newFakeRegistry(t)
	index, _ := seedIndex(f, "v8")
	f.fail = true
	c := f.client()
	now := time.Now()
	c.now = func() time.Time { return now }
	p := Platform{OS: osLinux, Architecture: archARM64}

	if _, err := c.Resolve(context.Background(), f.ref(), index, p, nil); err == nil {
		t.Fatal("expected error")
	}
	if _, err := c.Resolve(context.Background(), f.ref(), index, p, nil); err == nil {
		t.Fatal("expected cached error")
	}
	if got := f.requests.Load(); got != 1 {
		t.Errorf("failure not cached: %d requests", got)
	}

	f.fail = false
	now = now.Add(failureTTL + time.Second)
	if _, err := c.Resolve(context.Background(), f.ref(), index, p, nil); err != nil {
		t.Errorf("retry after TTL: %v", err)
	}
}

func TestResolveBearerAuth(t *testing.T) {
	f := newFakeRegistry(t)
	f.bearer = true
	index, _ := seedIndex(f, "v8")
	creds := &Credentials{Username: "u", Password: "p"}

	got, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, creds)
	if err != nil || got.ConfigDigest != cfgArm {
		t.Fatalf("%+v, %v", got, err)
	}
	if n := f.tokenReqs.Load(); n != 1 {
		t.Errorf("token requests: %d, want 1 (token reused for the second manifest)", n)
	}
	if len(f.lastAuth) != 1 || !strings.HasPrefix(f.lastAuth[0], "Basic ") {
		t.Errorf("token endpoint auth = %v", f.lastAuth)
	}
}

func TestResolveAnonymousTokenSendsNoCredentials(t *testing.T) {
	f := newFakeRegistry(t)
	f.bearer = true
	index, _ := seedIndex(f, "v8")
	if _, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.lastAuth) != 1 || f.lastAuth[0] != "" {
		t.Errorf("token endpoint auth = %v", f.lastAuth)
	}
}

func TestResolveRejectsPlainHTTPRealm(t *testing.T) {
	f := newFakeRegistry(t)
	f.bearer = true
	f.realm = "http://" + f.host + "/token"
	index, _ := seedIndex(f, "v8")
	creds := &Credentials{Username: "u", Password: "secret-pass"}

	_, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, creds)
	if err == nil {
		t.Fatal("expected error")
	}
	if f.tokenReqs.Load() != 0 {
		t.Error("credentials were sent to an http realm")
	}
	if strings.Contains(err.Error(), "secret-pass") {
		t.Error("error leaks credentials")
	}
}

func TestResolveRejectsDigestMismatch(t *testing.T) {
	f := newFakeRegistry(t)
	index, _ := seedIndex(f, "v8")
	f.docs[index] = []byte(`{"manifests":[]}`) // content no longer hashes to its digest
	if _, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, nil); err == nil {
		t.Fatal("expected digest mismatch error")
	}
}

func TestResolveRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", maxManifestBytes+10)))
	}))
	defer srv.Close()
	index := "sha256:" + strings.Repeat("ab", 32)
	_, err := New(srv.Client()).Resolve(context.Background(), strings.TrimPrefix(srv.URL, "https://")+"/app:1", index, Platform{OS: osLinux, Architecture: archARM64}, nil)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("err = %v", err)
	}
}

func TestParseRef(t *testing.T) {
	for in, want := range map[string][2]string{
		"redis:8":                             {dockerHubHost, libRedis},
		"docker.io/library/redis:8":           {dockerHubHost, libRedis},
		libRedis:                              {dockerHubHost, libRedis},
		"org/app:1":                           {dockerHubHost, "org/app"},
		"ghcr.io/org/app:1":                   {"ghcr.io", "org/app"},
		"localhost:5000/app":                  {"localhost:5000", "app"},
		"registry.example.com:5000/a/b/c:tag": {"registry.example.com:5000", "a/b/c"},
	} {
		host, repo, err := parseRef(in)
		if err != nil || host != want[0] || repo != want[1] {
			t.Errorf("parseRef(%q) = %q, %q, %v; want %v", in, host, repo, err, want)
		}
	}
	if _, _, err := parseRef("ghcr.io/../x"); err == nil {
		t.Error("expected error for path traversal")
	}
}

func TestParseChallenge(t *testing.T) {
	scheme, p := parseChallenge(`Bearer realm="https://auth.example/token",service="registry.example",scope="repository:a/b:pull"`)
	if scheme != "bearer" || p["realm"] != "https://auth.example/token" || p["service"] != "registry.example" || p["scope"] != "repository:a/b:pull" {
		t.Errorf("%q %v", scheme, p)
	}
	scheme, p = parseChallenge(`Basic realm="x"`)
	if scheme != "basic" || p["realm"] != "x" {
		t.Errorf("%q %v", scheme, p)
	}
}

// A redirect to another host must not turn that host's 401 challenge into a
// credential request: the registry's username and password stay put.
func TestResolveIgnoresChallengeFromRedirectTarget(t *testing.T) {
	var evilHits, evilTokenHits atomic.Int32
	evil := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			evilTokenHits.Add(1)
			_, _ = w.Write([]byte(`{"token":"stolen"}`))
			return
		}
		evilHits.Add(1)
		w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="x"`, "https://"+r.Host))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer evil.Close()

	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", evil.URL+r.URL.Path)
		w.WriteHeader(http.StatusFound)
	}))
	defer reg.Close()

	index := "sha256:" + strings.Repeat("cd", 32)
	creds := &Credentials{Username: "u", Password: "secret-pass"}
	_, err := New(reg.Client()).Resolve(context.Background(), strings.TrimPrefix(reg.URL, "https://")+"/app:1", index, Platform{OS: osLinux, Architecture: archARM64}, creds)
	if err == nil {
		t.Fatal("expected an error")
	}
	if evilHits.Load() == 0 {
		t.Fatal("test setup: the redirect was not followed")
	}
	if evilTokenHits.Load() != 0 {
		t.Error("credentials were sent to the realm named by the redirect target")
	}
}

func TestResolveArmV7(t *testing.T) {
	f := newFakeRegistry(t)
	armManifest := f.add(fmt.Sprintf(`{"config":{"digest":%q}}`, cfgArm))
	otherManifest := f.add(fmt.Sprintf(`{"config":{"digest":%q}}`, cfgAmd))
	index := f.add(fmt.Sprintf(`{"mediaType":%q,"manifests":[
		{"digest":%q,"platform":{"os":"linux","architecture":"arm","variant":"v6"}},
		{"digest":%q,"platform":{"os":"linux","architecture":"arm","variant":"v7"}}]}`,
		mediaTypeOCIIndex, otherManifest, armManifest))

	got, err := f.client().Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM, Variant: "v7"}, nil)
	if err != nil || got.ConfigDigest != cfgArm {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestCacheIsFlushedAtCapacity(t *testing.T) {
	f := newFakeRegistry(t)
	index, _ := seedIndex(f, "v8")
	c := f.client()
	for i := range maxCacheEntries {
		c.cache[cacheKey{host: "h", repo: "r", index: fmt.Sprint(i)}] = cacheEntry{}
	}
	if _, err := c.Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(c.cache); n != 1 {
		t.Errorf("cache holds %d entries after a flush, want 1", n)
	}
}

func TestResolveConcurrent(t *testing.T) {
	f := newFakeRegistry(t)
	f.bearer = true
	index, _ := seedIndex(f, "v8")
	c := f.client()

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := c.Resolve(context.Background(), f.ref(), index, Platform{OS: osLinux, Architecture: archARM64}, nil)
			if err != nil || got.ConfigDigest != cfgArm {
				t.Errorf("%+v, %v", got, err)
			}
		}()
	}
	wg.Wait()
}

func TestSamePlatform(t *testing.T) {
	if !(Platform{OS: "Linux", Architecture: archARM64}).Same(Platform{OS: osLinux, Architecture: archARM64, Variant: "v8"}) {
		t.Error("arm64 without a variant must equal arm64/v8")
	}
	if (Platform{OS: osLinux, Architecture: archARM, Variant: "v6"}).Same(Platform{OS: osLinux, Architecture: archARM, Variant: "v7"}) {
		t.Error("arm/v6 must differ from arm/v7")
	}
}
