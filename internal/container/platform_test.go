package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	connect "connectrpc.com/connect"
	"github.com/moby/moby/client"

	"dmanager/internal/db"
	dmregistry "dmanager/internal/registry"
)

const (
	platArmManifest = "sha256:arm-manifest"
	platLocalID     = "sha256:aaaa-local-image-id"
	platRemoteIdx   = "sha256:index-new"
	platOldIdx      = "sha256:index-old"
	platMediaIdx    = "application/vnd.oci.image.index.v1+json"
	platMediaMan    = "application/vnd.oci.image.manifest.v1+json"
	platCtrID       = "platform-ctr"
)

type fakeResolver struct {
	calls atomic.Int32
	res   dmregistry.Resolution
	err   error
	got   dmregistry.Platform
}

func (f *fakeResolver) Resolve(_ context.Context, _, _ string, p dmregistry.Platform, _ *dmregistry.Credentials) (dmregistry.Resolution, error) {
	f.calls.Add(1)
	f.got = p
	return f.res, f.err
}

type platEnv struct {
	svc         *Service
	q           *db.Queries
	resolver    *fakeResolver
	distCalls   atomic.Int32
	mutating    atomic.Int32 // stop/rename/create/remove calls
	pulls       atomic.Int32
	mediaType   string
	platforms   string
	repoDigests string
	pulledID    string // image ID the tag resolves to after a pull

	// containerd image store: images report their manifests.
	containerd     bool
	localManifest  string
	pulledManifest string
	notifications  atomic.Int32
	notified       []string
	mu             sync.Mutex
}

func (e *platEnv) manifestsJSON(manifest string) string {
	if !e.containerd {
		return ""
	}
	return fmt.Sprintf(`,"Descriptor":{"digest":"sha256:index"},"Manifests":[
		{"ID":"sha256:other","Kind":"image","Available":true,"ImageData":{"Platform":{"os":"linux","architecture":"amd64"}}},
		{"ID":"sha256:att","Kind":"attestation","Available":true},
		{"ID":%q,"Kind":"image","Available":true,"ImageData":{"Platform":{"os":"linux","architecture":"arm64","variant":"v8"}}}]`, manifest)
}

func newPlatEnv(t *testing.T, imageRef string, flagged, autoUpdate int64) *platEnv {
	t.Helper()
	dbConn, q := newTestDB(t)
	e := &platEnv{
		q: q, resolver: &fakeResolver{},
		mediaType:   platMediaIdx,
		platforms:   `[{"architecture":"arm64","os":"linux"}]`,
		repoDigests: fmt.Sprintf(`["app@%s"]`, platOldIdx),
		pulledID:    platLocalID,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/_ping"):
			w.Header().Set("API-Version", "1.50")
			_, _ = w.Write([]byte("OK"))
		case strings.Contains(p, "/distribution/"):
			e.distCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"Descriptor":{"mediaType":%q,"digest":%q},"Platforms":%s}`, e.mediaType, platRemoteIdx, e.platforms)
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/containers/"+platCtrID+"/json"):
			_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/app","Image":%q,"Config":{"Image":%q},"State":{"Status":"running","Running":true},"HostConfig":{}}`, platCtrID, platLocalID, imageRef)
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/images/"+platLocalID+"/json"):
			_, _ = fmt.Fprintf(w, `{"Id":%q,"RepoDigests":%s,"Os":"linux","Architecture":"arm64"%s}`, platLocalID, e.repoDigests, e.manifestsJSON(e.localManifest))
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/json") && strings.Contains(p, "/images/"):
			_, _ = fmt.Fprintf(w, `{"Id":%q,"Os":"linux","Architecture":"arm64"%s}`, e.pulledID, e.manifestsJSON(e.pulledManifest))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/images/create"):
			e.pulls.Add(1)
			_, _ = w.Write([]byte(`{"status":"Status: Image is up to date"}`))
		default:
			if r.Method != http.MethodGet {
				e.mutating.Add(1)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	dc, err := client.New(client.WithHost(server.URL), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	e.svc = NewService(dbConn, NewBroker(), dc, slog.Default(), nil, nil)
	e.svc.platforms = e.resolver
	if err := q.SaveContainer(context.Background(), db.SaveContainerParams{
		ID: platCtrID, Name: "app", Image: imageRef, ImageID: platLocalID, State: stateRunning,
		UpdateAvailable: flagged, AutoUpdate: autoUpdate,
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *platEnv) flag(t *testing.T) int64 {
	t.Helper()
	c, err := e.q.GetContainer(context.Background(), platCtrID)
	if err != nil {
		t.Fatal(err)
	}
	return c.UpdateAvailable
}

func (e *platEnv) check(t *testing.T) bool {
	t.Helper()
	got, _, err := e.svc.checkContainerUpdatesInternal(context.Background(), platCtrID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The index changed but the image for this platform is the one installed.
func TestCheckIndexChangeWithSamePlatformImageIsNotAnUpdate(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)
	e.resolver.res = dmregistry.Resolution{ConfigDigest: platLocalID, ManifestDigest: "sha256:m"}

	if e.check(t) {
		t.Error("reported an update although the platform image is unchanged")
	}
	if e.flag(t) != 0 {
		t.Error("flag not cleared")
	}
	if e.resolver.got.Architecture != "arm64" || e.resolver.got.OS != "linux" {
		t.Errorf("resolved for platform %+v", e.resolver.got)
	}
}

func TestCheckRealPlatformChangeIsAnUpdate(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 0, 0)
	e.resolver.res = dmregistry.Resolution{ConfigDigest: "sha256:different", ManifestDigest: "sha256:m"}

	if !e.check(t) {
		t.Error("platform image changed but no update reported")
	}
	if e.flag(t) != 1 {
		t.Error("flag not set")
	}
}

// Any resolution failure leaves today's result: flagged stays flagged and a
// clean container is never cleared or newly flagged differently.
func TestCheckResolutionFailureFallsBack(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)
	e.resolver.err = errors.New("registry unreachable")

	if !e.check(t) {
		t.Error("fallback must report what the index digest comparison reports")
	}
	if e.flag(t) != 1 {
		t.Error("a failure must not clear the flag")
	}
}

func TestCheckSkipsResolutionWhenNotNeeded(t *testing.T) {
	t.Run("index digest already local", func(t *testing.T) {
		e := newPlatEnv(t, "redis:8", 1, 0)
		e.repoDigests = fmt.Sprintf(`["app@%s"]`, platRemoteIdx)
		if e.check(t) || e.flag(t) != 0 {
			t.Error("expected no update")
		}
		if n := e.resolver.calls.Load(); n != 0 {
			t.Errorf("resolver called %d times", n)
		}
	})
	t.Run("single-platform manifest", func(t *testing.T) {
		e := newPlatEnv(t, "redis:8", 0, 0)
		e.mediaType = platMediaMan
		if !e.check(t) {
			t.Error("expected today's result (update)")
		}
		if n := e.resolver.calls.Load(); n != 0 {
			t.Errorf("resolver called %d times", n)
		}
	})
	t.Run("registry reports no platforms", func(t *testing.T) {
		e := newPlatEnv(t, "redis:8", 0, 0)
		e.platforms = `[]`
		if !e.check(t) {
			t.Error("expected today's result (update)")
		}
		if n := e.resolver.calls.Load(); n != 0 {
			t.Errorf("resolver called %d times", n)
		}
	})
}

func TestCheckPinnedRefMakesNoRegistryCall(t *testing.T) {
	e := newPlatEnv(t, "redis:8.0@sha256:"+strings.Repeat("ab", 32), 1, 1)

	if e.check(t) {
		t.Error("pinned ref reported an update")
	}
	if e.flag(t) != 0 {
		t.Error("pinned ref stayed flagged")
	}
	if e.distCalls.Load() != 0 || e.resolver.calls.Load() != 0 {
		t.Errorf("registry contacted: distribution=%d resolver=%d", e.distCalls.Load(), e.resolver.calls.Load())
	}
}

// Manual upgrade: the tag resolves to the image already running.
func TestUpgradeWithUnchangedImageIDDoesNotRecreate(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)

	resp, err := e.svc.upgradeContainerInternal(context.Background(), platCtrID)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Id != platCtrID || resp.PreviousImageId != platLocalID || resp.CurrentImageId != platLocalID {
		t.Errorf("unexpected response %+v", resp)
	}
	if n := e.mutating.Load(); n != 0 {
		t.Errorf("%d container-changing calls", n)
	}
	if e.flag(t) != 0 {
		t.Error("flag not cleared")
	}
	c, _ := e.q.GetContainer(context.Background(), platCtrID)
	if c.LastUpdatedAt != nil {
		t.Errorf("last_updated_at set for a no-op upgrade: %v", c.LastUpdatedAt)
	}
}

// Auto-update: a flag that survives the platform check (resolution failed)
// leads to an upgrade attempt, which is a no-op for an unchanged image.
func TestSchedulerAutoUpdateNoOpForUnchangedImage(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 0, 1)
	e.resolver.err = errors.New("registry unreachable")

	gotify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.notifications.Add(1)
		e.mu.Lock()
		e.notified = append(e.notified, string(body))
		e.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer gotify.Close()
	_ = e.q.UpdateSetting(context.Background(), db.UpdateSettingParams{Key: "gotify_url", Value: gotify.URL})
	_ = e.q.UpdateSetting(context.Background(), db.UpdateSettingParams{Key: "gotify_token", Value: "tok"})

	e.svc.checkAllContainers(context.Background())

	e.mu.Lock()
	for _, body := range e.notified {
		if strings.Contains(body, "Auto-Update Succeeded") || strings.Contains(body, "Auto-Update Failed") {
			t.Errorf("unexpected notification for a no-op upgrade: %s", body)
		}
	}
	e.mu.Unlock()
	if e.pulls.Load() != 1 {
		t.Errorf("pulls = %d, want 1", e.pulls.Load())
	}
	if n := e.mutating.Load(); n != 0 {
		t.Errorf("%d container-changing calls", n)
	}
	if e.flag(t) != 0 {
		t.Error("flag not cleared after the no-op upgrade")
	}
}

func TestUpgradeWithChangedImageStillRecreates(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)
	e.pulledID = "sha256:bbbb-new-image"

	_, err := e.svc.upgradeContainerInternal(context.Background(), platCtrID)
	if err == nil {
		t.Fatal("expected the mock to fail the recreate steps")
	}
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		t.Fatalf("err = %v", err)
	}
	if e.mutating.Load() == 0 {
		t.Error("a changed image must proceed to stop/rename/recreate")
	}
}

func TestIsPinnedRef(t *testing.T) {
	for ref, want := range map[string]bool{
		"redis:8":           false,
		"host:5000/img:tag": false,
		"redis@sha256:" + strings.Repeat("a", 64):   true,
		"redis:8@sha256:" + strings.Repeat("a", 64): true,
	} {
		if got := isPinnedRef(ref); got != want {
			t.Errorf("isPinnedRef(%q) = %v, want %v", ref, got, want)
		}
	}
}

// A pinned container's manual upgrade pulls the same digest and is a no-op.
func TestUpgradePinnedRefIsNoOp(t *testing.T) {
	e := newPlatEnv(t, "redis:8@sha256:"+strings.Repeat("ab", 32), 0, 0)

	resp, err := e.svc.upgradeContainerInternal(context.Background(), platCtrID)
	if err != nil {
		t.Fatal(err)
	}
	if resp.PreviousImageId != resp.CurrentImageId {
		t.Errorf("unexpected response %+v", resp)
	}
	if n := e.mutating.Load(); n != 0 {
		t.Errorf("%d container-changing calls", n)
	}
}

// containerd image store: the image ID is not a config digest, so the local
// platform manifest is compared with the registry's.
func TestCheckContainerdPlatformManifestMatch(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)
	e.containerd = true
	e.localManifest = platArmManifest
	e.resolver.res = dmregistry.Resolution{ConfigDigest: "sha256:cfg", ManifestDigest: platArmManifest}

	if e.check(t) || e.flag(t) != 0 {
		t.Error("same platform manifest must not be an update")
	}

	e.resolver.res.ManifestDigest = "sha256:arm-manifest-new"
	if !e.check(t) || e.flag(t) != 1 {
		t.Error("a different platform manifest must be an update")
	}
}

func TestUpgradeContainerdSamePlatformManifestIsNoOp(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)
	e.containerd = true
	e.localManifest = platArmManifest
	e.pulledManifest = platArmManifest
	e.pulledID = "sha256:new-index" // the index changed, the image did not

	resp, err := e.svc.upgradeContainerInternal(context.Background(), platCtrID)
	if err != nil {
		t.Fatal(err)
	}
	if resp.PreviousImageId != platLocalID || resp.CurrentImageId != platLocalID {
		t.Errorf("unexpected response %+v", resp)
	}
	if n := e.mutating.Load(); n != 0 {
		t.Errorf("%d container-changing calls", n)
	}
	if e.flag(t) != 0 {
		t.Error("flag not cleared")
	}
}

func TestUpgradeContainerdChangedPlatformManifestRecreates(t *testing.T) {
	e := newPlatEnv(t, "redis:8", 1, 0)
	e.containerd = true
	e.localManifest = platArmManifest
	e.pulledManifest = "sha256:arm-manifest-new"
	e.pulledID = "sha256:new-index"

	_, _ = e.svc.upgradeContainerInternal(context.Background(), platCtrID)
	if e.mutating.Load() == 0 {
		t.Error("a changed platform manifest must proceed to recreate")
	}
}
