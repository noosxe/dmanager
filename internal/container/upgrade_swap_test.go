package container

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect"
	"github.com/moby/moby/client"

	"dmanager/internal/auth"
	"dmanager/internal/db"
	v1 "dmanager/internal/gen/proto/dmanager/v1"
)

const (
	raceOldID     = "old-container-123"
	raceNewID     = "new-container-999"
	raceName      = "upgrade-race-test"
	raceDigest    = "sha256:digest"
	raceOldLabels = `{"example.com/version":"1"}`
	raceNewLabels = `{"example.com/version":"2"}`
)

// monitorUpsert writes a container row the way the Docker event monitor does:
// with the container's current facts and default settings.
func monitorUpsert(t *testing.T, queries *db.Queries, id, name, state string) {
	t.Helper()
	if err := queries.UpsertContainerFromEvent(context.Background(), db.UpsertContainerFromEventParams{
		ID: id, Name: name, Image: testImageNginx, ImageID: testNewImageID, State: state, Labels: raceNewLabels,
	}); err != nil {
		t.Errorf("monitor upsert %s: %v", id, err)
	}
}

// TestUpgradeContainerRecordSwap runs a whole upgrade with the event monitor's
// writes landing at different points, and checks that exactly one row, for the
// new container, is left with the old row's settings.
func TestUpgradeContainerRecordSwap(t *testing.T) {
	for _, tc := range []struct {
		name string
		// onCreate and onStart run while the Docker API handles the call,
		// which is before the upgrade reaches its DB step.
		onCreate func(t *testing.T, q *db.Queries)
		onStart  func(t *testing.T, q *db.Queries)
	}{
		{name: "no monitor row"},
		{
			name: "monitor inserts the new id first",
			onCreate: func(t *testing.T, q *db.Queries) {
				monitorUpsert(t, q, raceNewID, raceName, "created")
			},
		},
		{
			name: "old row already deleted",
			onStart: func(t *testing.T, q *db.Queries) {
				if err := q.DeleteContainer(context.Background(), raceOldID); err != nil {
					t.Errorf("delete old row: %v", err)
				}
			},
		},
		{
			name: "old row deleted and monitor row present",
			onCreate: func(t *testing.T, q *db.Queries) {
				monitorUpsert(t, q, raceNewID, raceName, "created")
			},
			onStart: func(t *testing.T, q *db.Queries) {
				if err := q.DeleteContainer(context.Background(), raceOldID); err != nil {
					t.Errorf("delete old row: %v", err)
				}
			},
		},
		{
			name: "rename event for the old id before the swap",
			onCreate: func(t *testing.T, q *db.Queries) {
				monitorUpsert(t, q, raceOldID, upgradeAsideName(raceName, raceOldID), stateExited)
				monitorUpsert(t, q, raceNewID, raceName, "created")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbConn, queries := newTestDB(t)
			ctx := context.Background()
			checkedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			if err := queries.SaveContainer(ctx, db.SaveContainerParams{
				ID: raceOldID, Name: raceName, Image: testImageNginx, ImageID: testOldImageID,
				State: stateRunning, AutoUpdate: 1, UpdateAvailable: 1,
				LatestImageDigest: raceDigest, LastCheckedAt: checkedAt, UpdatedAt: time.Now(),
			}); err != nil {
				t.Fatalf("seed: %v", err)
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				p := r.URL.Path
				switch {
				case strings.HasSuffix(p, "/_ping"):
					w.Header().Set("API-Version", "1.45")
					_, _ = w.Write([]byte("OK"))
				case r.Method == http.MethodGet && strings.HasSuffix(p, "/containers/"+raceOldID+"/json"):
					_, _ = fmt.Fprintf(w, `{"Id":"%s","Name":"/%s","Image":"sha256:old","Config":{"Image":"%s"},"State":{"Status":"running","Running":true},"HostConfig":{}}`, raceOldID, raceName, testImageNginx)
				case r.Method == http.MethodGet && strings.HasSuffix(p, "/containers/"+raceNewID+"/json"):
					_, _ = fmt.Fprintf(w, `{"Id":"%s","Name":"/%s","Config":{"Image":"%s","Labels":%s},"State":{"Status":"running","Running":true}}`, raceNewID, raceName, testImageNginx, raceNewLabels)
				case strings.HasSuffix(p, "/images/create"):
					_, _ = w.Write([]byte(`{"status":"pulling..."}`))
				case strings.HasSuffix(p, "/images/"+testImageNginx+"/json"):
					_, _ = w.Write([]byte(`{"Id":"sha256:new"}`))
				case strings.HasSuffix(p, "/containers/create"):
					if tc.onCreate != nil {
						tc.onCreate(t, queries)
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprintf(w, `{"Id":"%s"}`, raceNewID)
				case strings.HasSuffix(p, "/containers/"+raceNewID+"/start"):
					if tc.onStart != nil {
						tc.onStart(t, queries)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()

			dockerClient, err := client.New(client.WithHost(server.URL), client.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatalf("docker client: %v", err)
			}
			svc := NewService(dbConn, NewBroker(), dockerClient, slog.Default(), nil, nil)
			adminCtx := auth.WithUser(ctx, db.User{Role: roleAdmin})

			if _, err := svc.UpgradeContainer(adminCtx, connect.NewRequest(&v1.UpgradeContainerRequest{Id: raceOldID})); err != nil {
				t.Fatalf("upgrade: %v", err)
			}

			assertSwapped := func(stage string) {
				t.Helper()
				rows, err := queries.ListContainers(ctx)
				if err != nil {
					t.Fatalf("%s: list: %v", stage, err)
				}
				if len(rows) != 1 {
					t.Fatalf("%s: expected exactly one row, got %+v", stage, rows)
				}
				got := rows[0]
				if got.ID != raceNewID || got.Name != raceName || got.ImageID != testNewImageID || got.State != stateRunning {
					t.Errorf("%s: unexpected container facts: %+v", stage, got)
				}
				if got.AutoUpdate != 1 || got.UpdateAvailable != 0 || got.LatestImageDigest != raceDigest {
					t.Errorf("%s: settings not carried over: %+v", stage, got)
				}
				if at, ok := got.LastCheckedAt.(time.Time); !ok || !at.Equal(checkedAt) {
					t.Errorf("%s: last_checked_at = %v, want %v", stage, got.LastCheckedAt, checkedAt)
				}
				if got.Labels != raceNewLabels {
					t.Errorf("%s: labels = %s, want %s", stage, got.Labels, raceNewLabels)
				}
				if _, err := queries.GetContainer(ctx, raceOldID); !errors.Is(err, sql.ErrNoRows) {
					t.Errorf("%s: old row must be gone, got: %v", stage, err)
				}
			}
			assertSwapped("after upgrade")

			// An event for the new container handled after the swap must keep
			// the settings.
			monitorUpsert(t, queries, raceNewID, raceName, stateRunning)
			assertSwapped("after a late event")
		})
	}
}
