package tailscale

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dmanager/internal/config"
	"tailscale.com/ipn/ipnstate"
)

const (
	testAuthKey  = "tskey-auth-test"
	testHostname = "dm-test"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestNewConfiguresServer(t *testing.T) {
	cfg := config.TailscaleConfig{
		AuthKey:  testAuthKey,
		Hostname: testHostname,
		StateDir: "/tmp/dm-ts-state",
		Port:     8080,
	}

	node := New(cfg, testLogger())

	if node.Server().AuthKey != testAuthKey {
		t.Errorf("expected auth key to be set explicitly on the tsnet server, got %q", node.Server().AuthKey)
	}
	if node.Server().Hostname != testHostname {
		t.Errorf("expected hostname %q, got %q", testHostname, node.Server().Hostname)
	}
	if node.Server().Dir != "/tmp/dm-ts-state" {
		t.Errorf("expected state dir /tmp/dm-ts-state, got %q", node.Server().Dir)
	}
	if node.port != 8080 {
		t.Errorf("expected tailnet port 8080, got %d", node.port)
	}
}

func TestNewIgnoresTsnetCredentialEnv(t *testing.T) {
	names := []string{"TS_AUTHKEY", "TS_AUTH_KEY", "TS_CLIENT_SECRET", "TS_CLIENT_ID", "TS_ID_TOKEN", "TS_AUDIENCE", "TSNET_FORCE_LOGIN"}
	for _, name := range names {
		t.Setenv(name, "from-env")
	}

	node := New(config.TailscaleConfig{Hostname: testHostname, StateDir: t.TempDir(), Port: 8080}, testLogger())

	if node.Server().AuthKey != "" {
		t.Errorf("auth key should stay empty, got %q", node.Server().AuthKey)
	}
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			t.Errorf("%s should be cleared for tsnet, still set", name)
		}
	}
}

func TestNeedsLoginError(t *testing.T) {
	up := errors.New("up cancelled")
	tests := []struct {
		name      string
		err       error
		saw, done bool
		wantErr   bool
	}{
		{"no up error", nil, true, false, false},
		{"login not requested", up, false, false, false},
		{"caller context ended", up, true, true, false},
		{"login requested", up, true, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := needsLoginError(tt.err, tt.saw, tt.done, "/state")
			if (got != nil) != tt.wantErr {
				t.Fatalf("got %v, wantErr %v", got, tt.wantErr)
			}
			if got != nil && (!IsTerminal(got) || !strings.Contains(got.Error(), "/state") || !strings.Contains(got.Error(), "tailscale.auth_key")) {
				t.Errorf("want terminal error naming the dir and the key, got %v", got)
			}
		})
	}
}

func TestRedactURLs(t *testing.T) {
	got := redactURLs("To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.example.com/a/abc123 now")
	if strings.Contains(got, "login.example.com") || strings.Contains(got, "abc123") || !strings.Contains(got, "<url redacted>") {
		t.Errorf("login URL not redacted: %q", got)
	}
}

func TestLoginURLNeverReachesLogs(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	node := New(config.TailscaleConfig{Hostname: testHostname, StateDir: t.TempDir(), Port: 8080}, logger)
	node.Server().UserLogf("go to: %s", "https://login.example.com/a/secret")
	node.Server().Logf("go to: %s", "https://login.example.com/a/secret")
	if strings.Contains(buf.String(), "secret") {
		t.Errorf("login URL leaked into logs: %s", buf.String())
	}
}

func TestWatchNeedsLoginFlagsAfterTwoObservations(t *testing.T) {
	old := needsLoginPoll
	needsLoginPoll = time.Millisecond
	defer func() { needsLoginPoll = old }()

	node := New(config.TailscaleConfig{Hostname: testHostname, StateDir: t.TempDir(), Port: 8080}, testLogger())
	node.probeFn = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "NeedsLogin"}, nil
	}
	var flag atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan struct{})
	go node.watchNeedsLogin(ctx, &flag, func() { close(cancelled) })
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not cancel on NeedsLogin")
	}
	if !flag.Load() {
		t.Error("flag not set")
	}
}

func TestWatchNeedsLoginIgnoresOtherStates(t *testing.T) {
	old := needsLoginPoll
	needsLoginPoll = time.Millisecond
	defer func() { needsLoginPoll = old }()

	node := New(config.TailscaleConfig{Hostname: testHostname, StateDir: t.TempDir(), Port: 8080}, testLogger())
	var calls atomic.Int32
	node.probeFn = func(context.Context) (*ipnstate.Status, error) {
		// A single NeedsLogin between other states must not count.
		if calls.Add(1)%2 == 0 {
			return &ipnstate.Status{BackendState: "NeedsLogin"}, nil
		}
		return &ipnstate.Status{BackendState: "Starting"}, nil
	}
	var flag atomic.Bool
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	node.watchNeedsLogin(ctx, &flag, func() { t.Error("cancel must not be called") })
	if flag.Load() {
		t.Error("flag set on isolated NeedsLogin")
	}
}

func TestStartRejectsUnusableStateDir(t *testing.T) {
	// A path occupied by a regular file can never be MkdirAll'ed, so Start
	// fails before touching the network.
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatalf("failed to create blocker file: %v", err)
	}

	cfg := config.TailscaleConfig{
		AuthKey:  testAuthKey,
		Hostname: testHostname,
		StateDir: blocker,
		Port:     80,
	}

	node := New(cfg, testLogger())
	if err := node.Start(context.Background()); err == nil {
		t.Error("expected Start to fail when the state dir cannot be created")
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	cfg := config.TailscaleConfig{
		AuthKey:  testAuthKey,
		Hostname: testHostname,
		StateDir: t.TempDir(),
		Port:     80,
	}

	node := New(cfg, testLogger())
	if err := node.Close(); err != nil {
		t.Errorf("first Close must succeed, got %v", err)
	}
	if err := node.Close(); err != nil {
		t.Errorf("second Close must not report an error, got %v", err)
	}
}

func TestForwardedProtoHTTPSForcesHeader(t *testing.T) {
	var seen string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("X-Forwarded-Proto")
		w.WriteHeader(http.StatusOK)
	})

	// A spoofed inbound value must not survive: on the TLS listener https
	// is the truth, so Set overwrites whatever the client sent.
	h := forwardedProtoHTTPS(inner)
	req := httptest.NewRequest(http.MethodGet, "http://dmanager.example/v1/whoami", nil)
	req.Header.Set("X-Forwarded-Proto", "http")
	w := httptest.NewRecorder()

	h.ServeHTTP(w, req)

	if seen != "https" {
		t.Errorf("expected X-Forwarded-Proto forced to https, got %q", seen)
	}
	if w.Code != http.StatusOK {
		t.Errorf("expected inner handler to run, got status %d", w.Code)
	}
}

func TestSnapshotNilNode(t *testing.T) {
	// The disabled-feature case: serve.go passes the nil *Node straight
	// through the admin status source interface.
	var node *Node
	snap := node.Snapshot(context.Background())
	if snap.Enabled {
		t.Error("expected nil node to report disabled")
	}
	if snap.State != StateDisabled {
		t.Errorf("expected state %q, got %q", StateDisabled, snap.State)
	}
}

func TestSnapshotUnstartedNode(t *testing.T) {
	node := New(config.TailscaleConfig{
		AuthKey:      testAuthKey,
		Hostname:     testHostname,
		Port:         8080,
		HTTPSEnabled: true,
	}, testLogger())

	snap := node.Snapshot(context.Background())
	if !snap.Enabled {
		t.Error("expected constructed node to report enabled")
	}
	if snap.State != StateStarting {
		t.Errorf("expected state %q before Start returns, got %q", StateStarting, snap.State)
	}
	if snap.Hostname != testHostname {
		t.Errorf("expected hostname %q, got %q", testHostname, snap.Hostname)
	}
	if snap.Port != 443 {
		t.Errorf("expected HTTPS mode to report port 443 regardless of tailscale.port, got %d", snap.Port)
	}
	if !snap.HTTPSEnabled {
		t.Error("expected https_enabled true")
	}
}

func TestSnapshotFailedStart(t *testing.T) {
	node := New(config.TailscaleConfig{
		AuthKey:      testAuthKey,
		Hostname:     testHostname,
		StateDir:     filepath.Join(t.TempDir(), "state"),
		HTTPSEnabled: false,
	}, testLogger())

	// A pre-cancelled context makes Up fail immediately (degraded mode)
	// without contacting any control plane.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := node.Start(ctx); err == nil {
		t.Fatal("expected Start with cancelled context to fail")
	}

	snap := node.Snapshot(context.Background())
	if snap.State != StateFailed {
		t.Errorf("expected state %q, got %q", StateFailed, snap.State)
	}
	if snap.Err == "" {
		t.Error("expected failure detail in Err")
	}
	if snap.Enabled != true {
		t.Error("expected enabled true (auth key configured)")
	}
}

// selfSignedCert returns a throwaway localhost certificate so the h2 wiring
// tests below can run a real TLS listener without a tsnet backend.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// startH2CapableServer wires a TLS listener exactly the way serveHTTPS does:
// the newTailnetTLSConfig shape (NextProtos h2+http/1.1, GetCertificate from
// a LocalClient) plus the http.Server Protocols enabling HTTP/2. The
// certificate is swapped for a self-signed one since no tsnet backend is
// present; everything else about the negotiation path is real.
func startH2CapableServer(t *testing.T, h http.Handler) string {
	t.Helper()
	getCert := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return nil, errors.New("no tsnet backend in test")
	}
	cfg := newTailnetTLSConfig(getCert)
	cfg.Certificates = []tls.Certificate{selfSignedCert(t)}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatalf("tls listen: %v", err)
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetHTTP2(true)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func TestTailnetTLSConfigAdvertisesH2(t *testing.T) {
	cfg := newTailnetTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return nil, errors.New("not used")
	})
	if got, want := cfg.NextProtos, []string{"h2", "http/1.1"}; !slices.Equal(got, want) {
		t.Errorf("NextProtos = %v, want %v", got, want)
	}
	if cfg.GetCertificate == nil {
		t.Error("GetCertificate must be set (delegates to the node's local client)")
	}
}

func TestH2WiringNegotiatesHTTP2(t *testing.T) {
	addr := startH2CapableServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// An HTTP/2-capable client must negotiate h2 via ALPN and get a real
	// HTTP/2 response through the registered handler.
	// HTTP/2-only client: offers just h2 via ALPN, so no silent HTTP/1.1
	// fallback is possible.
	h2Protocols := new(http.Protocols)
	h2Protocols.SetHTTP2(true)
	h2tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test-only self-signed listener
		Protocols:       h2Protocols,
	}
	req, err := http.NewRequest(http.MethodGet, "https://"+addr+"/", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := h2tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("h2 round trip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, want := resp.Proto, "HTTP/2.0"; got != want {
		t.Errorf("h2-capable client negotiated %q, want %q", got, want)
	}

	// An HTTP/1.1-only client must keep working on the same listener.
	h1tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test-only self-signed listener
	req1, err := http.NewRequest(http.MethodGet, "https://"+addr+"/", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp1, err := h1tr.RoundTrip(req1)
	if err != nil {
		t.Fatalf("h1 round trip: %v", err)
	}
	defer func() { _ = resp1.Body.Close() }()
	if got, want := resp1.Proto, "HTTP/1.1"; got != want {
		t.Errorf("h1 client negotiated %q, want %q", got, want)
	}
}

func TestServeSelectedRunsOnlyHTTPInHTTPMode(t *testing.T) {
	var httpRan, httpsRan bool
	err := serveSelected(false,
		func() error { httpRan = true; return nil },
		func() error { httpsRan = true; return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !httpRan || httpsRan {
		t.Errorf("HTTP mode: http=%v https=%v, want only http", httpRan, httpsRan)
	}
}

func TestServeSelectedRunsOnlyHTTPSInHTTPSMode(t *testing.T) {
	var httpRan, httpsRan bool
	wantErr := errors.New("boom")
	err := serveSelected(true,
		func() error { httpRan = true; return nil },
		func() error { httpsRan = true; return wantErr },
	)
	if !errors.Is(err, wantErr) {
		t.Errorf("expected HTTPS error to propagate without HTTP fallback, got %v", err)
	}
	if httpRan || !httpsRan {
		t.Errorf("HTTPS mode: http=%v https=%v, want only https", httpRan, httpsRan)
	}
}

func TestServedPort(t *testing.T) {
	if got := servedPort(false, 8080); got != 8080 {
		t.Errorf("HTTP mode port = %d, want 8080", got)
	}
	if got := servedPort(true, 8080); got != 443 {
		t.Errorf("HTTPS mode port = %d, want 443", got)
	}
}

func TestHTTPSModeRequirementMessage(t *testing.T) {
	if !strings.Contains(httpsModeRequirement, "MagicDNS and HTTPS certificates") ||
		!strings.Contains(httpsModeRequirement, "not served as a fallback") {
		t.Errorf("HTTPS-mode failure message must name the tailnet requirements and the lack of HTTP fallback: %q", httpsModeRequirement)
	}
}
