package container

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"dmanager/internal/db"
)

// recordSwap describes the container that replaces an upgraded one.
type recordSwap struct {
	newID   string
	name    string
	image   string
	imageID string
	state   string
	// labels are the new container's encoded labels, nil when it could not be
	// inspected.
	labels *string
}

type txBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// swapContainerRecord moves the old container's record to the new container ID
// in one transaction, keeping the settings owned by the user and the scheduler
// (auto_update, latest_image_digest, last_checked_at, created_at).
//
// The Docker event monitor writes rows concurrently: it usually has already
// inserted one for the new ID, with default settings, which is replaced. If the
// old row is gone, the record is written from the existing snapshot taken
// before the upgrade.
func (s *Service) swapContainerRecord(ctx context.Context, existing db.Container, swap recordSwap) error {
	beginner, ok := s.db.(txBeginner)
	if !ok {
		return errors.New("database handle does not support transactions")
	}
	tx, err := beginner.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	// A no-op once committed.
	defer func() { _ = tx.Rollback() }()
	queries := db.New(s.db).WithTx(tx)

	labels := existing.Labels
	monitorRow, err := queries.GetContainer(ctx, swap.newID)
	switch {
	case err == nil:
		labels = monitorRow.Labels
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("query new container record: %w", err)
	}
	if swap.labels != nil {
		labels = *swap.labels
	}

	if err = queries.DeleteContainer(ctx, swap.newID); err != nil {
		return fmt.Errorf("delete new container record: %w", err)
	}

	now := time.Now()
	result, err := queries.UpdateContainerForUpgrade(ctx, db.UpdateContainerForUpgradeParams{
		ID:            swap.newID,
		Name:          swap.name,
		Image:         swap.image,
		ImageID:       swap.imageID,
		State:         swap.state,
		LastUpdatedAt: now,
		ID_2:          existing.ID,
	})
	if err != nil {
		return fmt.Errorf("move old container record: %w", err)
	}
	moved, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("move old container record: %w", err)
	}
	if moved == 0 {
		s.logger.Warn("Container upgrade: old record not found, saving the new record from the pre-upgrade snapshot", "old_container_id", existing.ID, "new_container_id", swap.newID)
		if err = queries.SaveContainer(ctx, db.SaveContainerParams{
			ID:                swap.newID,
			Name:              swap.name,
			Image:             swap.image,
			ImageID:           swap.imageID,
			State:             swap.state,
			AutoUpdate:        existing.AutoUpdate,
			UpdateAvailable:   0,
			LatestImageDigest: existing.LatestImageDigest,
			LastCheckedAt:     existing.LastCheckedAt,
			LastUpdatedAt:     now,
			UpdatedAt:         now,
		}); err != nil {
			return fmt.Errorf("save new container record: %w", err)
		}
	}

	// The row exists by now; this only brings its labels up to date.
	if err = queries.UpsertContainerFromEvent(ctx, db.UpsertContainerFromEventParams{
		ID:      swap.newID,
		Name:    swap.name,
		Image:   swap.image,
		ImageID: swap.imageID,
		State:   swap.state,
		Labels:  labels,
	}); err != nil {
		return fmt.Errorf("save new container labels: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}
