package repository

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/domain"
)

func TestSyncStateCompletionPreservesScheduleImmediate(t *testing.T) {
	pool, _ := integrationMetadataPool(t)
	ctx := context.Background()
	businessID := uuid.New()
	_, err := pool.Exec(ctx, "CREATE TABLE businesses (id uuid PRIMARY KEY)")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO businesses VALUES ($1)", businessID)
	require.NoError(t, err)
	for _, name := range []string{"000032_sync_state.up.sql", "000044_drift_alert_episodes.up.sql"} {
		migration, err := os.ReadFile("../../../../migrations/postgres/" + name)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, string(migration))
		require.NoError(t, err)
	}
	repo := NewSyncStateRepository(pool)
	require.NoError(t, repo.UpsertPending(ctx, businessID, "vk", "group"))
	read := func(t *testing.T) domain.SyncState {
		t.Helper()
		rows, err := repo.ListByBusinessID(ctx, businessID)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}
	id := read(t).ID
	now := time.Now().UTC().Truncate(time.Microsecond)
	next := now.Add(24 * time.Hour)
	for name, complete := range map[string]func(time.Time) error{
		"checked": func(version time.Time) error {
			return repo.MarkChecked(ctx, id, nil, nil, now, next, version)
		},
		"episode": func(version time.Time) error {
			_, err := repo.MarkCheckedEpisode(ctx, id, nil, nil, now, next, version)
			return err
		},
		"failure": func(version time.Time) error {
			return repo.MarkFailure(ctx, id, "timeout", now, next, version)
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, repo.ScheduleImmediate(ctx, businessID))
			version := read(t).UpdatedAt
			require.NoError(t, repo.ScheduleImmediate(ctx, businessID))
			immediate := read(t).NextCheckAt
			require.NoError(t, complete(version))
			current := read(t)
			require.True(t, immediate.Equal(current.NextCheckAt), "concurrent request lost: %v != %v", immediate, current.NextCheckAt)

			require.NoError(t, complete(current.UpdatedAt))
			got := read(t).NextCheckAt
			require.True(t, next.Equal(got), "normal schedule did not advance: %v != %v", next, got)
		})
	}
}
