package repository

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/tools"
)

// --- Postgres-only unit tests (pgxmock, no env required) -----------------

// newTestProjectRepoPG builds a projectRepository whose Mongo collections are
// nil — unsafe for cascade but perfect for pure-Postgres path coverage.
func newTestProjectRepoPG(t *testing.T) (*projectRepository, pgxmock.PgxPoolIface) {
	t.Helper()
	mockPool, err := pgxmock.NewPool()
	require.NoError(t, err)
	repo := &projectRepository{
		pool: mockPool,
		sb:   newStatementBuilder(),
	}
	return repo, mockPool
}

func TestProjectRepository_Create(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()

	t.Run("assigns id and timestamps on create", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		p := &domain.Project{
			BusinessID:    businessID,
			Name:          "Reviews",
			WhitelistMode: domain.WhitelistModeInherit,
			AllowedTools:  []string{},
			QuickActions:  []string{},
		}

		mockPool.ExpectExec(`INSERT INTO projects`).
			WithArgs(
				pgxmock.AnyArg(),
				pgxmock.AnyArg(),
				"Reviews",
				"",
				"",
				"inherit",
				[]string{},
				pgxmock.AnyArg(),
				[]string{},
				pgxmock.AnyArg(),
				pgxmock.AnyArg(),
			).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))

		err := repo.Create(ctx, p)
		require.NoError(t, err)
		assert.NotEqual(t, uuid.Nil, p.ID)
		assert.False(t, p.CreatedAt.IsZero())
		assert.False(t, p.UpdatedAt.IsZero())
		require.NoError(t, mockPool.ExpectationsWereMet())
	})

	t.Run("duplicate key maps to ErrProjectExists", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		mockPool.ExpectExec(`INSERT INTO projects`).
			WithArgs(
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(), pgxmock.AnyArg(),
			).
			WillReturnError(errors.New("ERROR: duplicate key value violates unique constraint \"idx_projects_business_name\""))

		err := repo.Create(ctx, &domain.Project{
			BusinessID:    businessID,
			Name:          "Reviews",
			WhitelistMode: domain.WhitelistModeAll,
		})
		assert.ErrorIs(t, err, domain.ErrProjectExists)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})
}

func TestProjectRepository_GetByID(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.New()
	businessID := uuid.New()
	now := time.Now()

	t.Run("returns project when row exists", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		rows := pgxmock.NewRows([]string{
			"id", "business_id", "name", "description", "system_prompt",
			"whitelist_mode", "allowed_tools", "approval_overrides", "quick_actions", "created_at", "updated_at",
		}).AddRow(projectID, businessID, "Reviews", "desc", "you reply to reviews",
			"explicit", []string{tools.TelegramSendChannelPost}, "{}", []string{"Reply nicely"},
			now, now)

		mockPool.ExpectQuery(`SELECT .+ FROM projects WHERE`).
			WithArgs(pgxmock.AnyArg()).
			WillReturnRows(rows)

		got, err := repo.GetByID(ctx, projectID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, projectID, got.ID)
		assert.Equal(t, domain.WhitelistModeExplicit, got.WhitelistMode)
		assert.Equal(t, []string{tools.TelegramSendChannelPost}, got.AllowedTools)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})

	t.Run("ErrNoRows maps to ErrProjectNotFound", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		mockPool.ExpectQuery(`SELECT .+ FROM projects WHERE`).
			WithArgs(pgxmock.AnyArg()).
			WillReturnError(pgx.ErrNoRows)

		got, err := repo.GetByID(ctx, projectID)
		assert.Nil(t, got)
		assert.ErrorIs(t, err, domain.ErrProjectNotFound)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})
}

func TestProjectRepository_ListByBusinessID(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()
	now := time.Now()

	t.Run("returns rows scoped to the business", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		rows := pgxmock.NewRows([]string{
			"id", "business_id", "name", "description", "system_prompt",
			"whitelist_mode", "allowed_tools", "approval_overrides", "quick_actions", "created_at", "updated_at",
		}).
			AddRow(uuid.New(), businessID, "Reviews", "", "", "all", []string{}, "{}", []string{}, now, now).
			AddRow(uuid.New(), businessID, "Posts", "", "", "inherit", []string{}, "{}", []string{}, now.Add(-time.Minute), now.Add(-time.Minute))

		mockPool.ExpectQuery(`SELECT .+ FROM projects WHERE .+ ORDER BY created_at DESC`).
			WithArgs(pgxmock.AnyArg()).
			WillReturnRows(rows)

		got, err := repo.ListByBusinessID(ctx, businessID)
		require.NoError(t, err)
		assert.Len(t, got, 2)
		assert.Equal(t, businessID, got[0].BusinessID)
		assert.Equal(t, businessID, got[1].BusinessID)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})

	t.Run("returns empty slice when no rows", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		rows := pgxmock.NewRows([]string{
			"id", "business_id", "name", "description", "system_prompt",
			"whitelist_mode", "allowed_tools", "approval_overrides", "quick_actions", "created_at", "updated_at",
		})

		mockPool.ExpectQuery(`SELECT .+ FROM projects WHERE`).
			WithArgs(pgxmock.AnyArg()).
			WillReturnRows(rows)

		got, err := repo.ListByBusinessID(ctx, businessID)
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Len(t, got, 0)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})
}

func TestProjectRepository_Update(t *testing.T) {
	ctx := context.Background()

	t.Run("bumps updated_at and returns nil on success", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		p := &domain.Project{
			ID:            uuid.New(),
			BusinessID:    uuid.New(),
			Name:          "Edited",
			Description:   "desc",
			SystemPrompt:  "sp",
			WhitelistMode: domain.WhitelistModeAll,
			AllowedTools:  []string{},
			QuickActions:  []string{"quick"},
		}

		mockPool.ExpectExec(`UPDATE projects SET`).
			WithArgs(
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(),
			).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))

		err := repo.Update(ctx, p)
		require.NoError(t, err)
		assert.False(t, p.UpdatedAt.IsZero())
		require.NoError(t, mockPool.ExpectationsWereMet())
	})

	t.Run("zero rows affected maps to ErrProjectNotFound", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)

		mockPool.ExpectExec(`UPDATE projects SET`).
			WithArgs(
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(),
			).
			WillReturnResult(pgxmock.NewResult("UPDATE", 0))

		err := repo.Update(ctx, &domain.Project{
			ID:            uuid.New(),
			BusinessID:    uuid.New(),
			Name:          "x",
			WhitelistMode: domain.WhitelistModeAll,
		})
		assert.ErrorIs(t, err, domain.ErrProjectNotFound)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})
}

func TestProjectRepository_Delete(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes the row and returns nil", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)
		id := uuid.New()

		mockPool.ExpectExec(`DELETE FROM projects WHERE`).
			WithArgs(pgxmock.AnyArg()).
			WillReturnResult(pgxmock.NewResult("DELETE", 1))

		err := repo.Delete(ctx, id)
		require.NoError(t, err)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})

	t.Run("zero rows affected maps to ErrProjectNotFound", func(t *testing.T) {
		repo, mockPool := newTestProjectRepoPG(t)
		id := uuid.New()

		mockPool.ExpectExec(`DELETE FROM projects WHERE`).
			WithArgs(pgxmock.AnyArg()).
			WillReturnResult(pgxmock.NewResult("DELETE", 0))

		err := repo.Delete(ctx, id)
		assert.ErrorIs(t, err, domain.ErrProjectNotFound)
		require.NoError(t, mockPool.ExpectationsWereMet())
	})
}

// --- Mongo cascade integration test (skips when MongoDB unavailable) ------

// setupMongoTestDBForProject requires an explicitly configured test MongoDB.
func setupMongoTestDBForProject(t *testing.T) *mongo.Database {
	t.Helper()
	ctx := context.Background()

	mongoURI := os.Getenv("MONGODB_TEST_URI")
	if mongoURI == "" {
		t.Skip("MONGODB_TEST_URI must explicitly name an isolated test MongoDB")
	}

	clientOpts := options.Client().
		ApplyURI(mongoURI).
		SetServerSelectionTimeout(2 * time.Second).
		SetConnectTimeout(2 * time.Second)
	client, err := mongo.Connect(clientOpts)
	if err != nil {
		t.Skipf("MongoDB not available: %v", err)
	}

	pingCtx, pingCancel := context.WithTimeout(ctx, 2*time.Second)
	defer pingCancel()
	if err := client.Ping(pingCtx, nil); err != nil {
		t.Skipf("MongoDB not reachable: %v", err)
	}

	t.Cleanup(func() {
		db := client.Database("test_onevoice_project")
		if err := db.Drop(ctx); err != nil {
			t.Logf("Warning: failed to drop test database: %v", err)
		}
		require.NoError(t, client.Disconnect(ctx))
	})

	return client.Database("test_onevoice_project")
}

// TestProjectRepository_CountConversationsByID verifies the Mongo count query
// that feeds the delete-confirmation dialog.
func TestProjectRepository_CountConversationsByID(t *testing.T) {
	db := setupMongoTestDBForProject(t)
	ctx := context.Background()

	projectID := uuid.New()
	otherProjectID := uuid.New()

	convColl := db.Collection("conversations")
	_, err := convColl.InsertMany(ctx, []any{
		bson.M{"_id": "c1", "project_id": projectID.String()},
		bson.M{"_id": "c2", "project_id": projectID.String()},
		bson.M{"_id": "c3", "project_id": projectID.String()},
		bson.M{"_id": "c4", "project_id": otherProjectID.String()},
	})
	require.NoError(t, err)

	repo := &projectRepository{
		pool:        nil,
		sb:          newStatementBuilder(),
		convColl:    convColl,
		msgColl:     db.Collection("messages"),
		pendingColl: db.Collection("pending_tool_calls"),
	}

	count, err := repo.CountConversationsByID(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 3, count)

	zero, err := repo.CountConversationsByID(ctx, uuid.New())
	require.NoError(t, err)
	assert.Equal(t, 0, zero)
}

// TestProjectRepository_HardDeleteCascade verifies the full cascade:
// Mongo messages → Mongo conversations → Postgres project row.
func TestProjectRepository_HardDeleteCascade(t *testing.T) {
	db := setupMongoTestDBForProject(t)
	ctx := context.Background()

	projectID := uuid.New()
	otherProjectID := uuid.New()

	convColl := db.Collection("conversations")
	msgColl := db.Collection("messages")
	pendingColl := db.Collection("pending_tool_calls")

	_, err := convColl.InsertMany(ctx, []any{
		bson.M{"_id": "c1", "project_id": projectID.String()},
		bson.M{"_id": "c2", "project_id": projectID.String()},
		bson.M{"_id": "c-other", "project_id": otherProjectID.String()},
	})
	require.NoError(t, err)

	_, err = msgColl.InsertMany(ctx, []any{
		bson.M{"_id": "m1", "conversation_id": "c1"},
		bson.M{"_id": "m2", "conversation_id": "c1"},
		bson.M{"_id": "m3", "conversation_id": "c2"},
		bson.M{"_id": "m4", "conversation_id": "c2"},
		bson.M{"_id": "m-other", "conversation_id": "c-other"},
	})
	require.NoError(t, err)

	// A pending batch on c1 carries a model_messages PII snapshot; a
	// "preparing" batch on c2 carries no expires_at, so the TTL sweep can
	// never reap it — the cascade MUST delete it explicitly.
	_, err = pendingColl.InsertMany(ctx, []any{
		bson.M{"_id": "b1", "conversation_id": "c1", "status": "pending", "model_messages": []byte(`[{"role":"user"}]`)},
		bson.M{"_id": "b2", "conversation_id": "c2", "status": "preparing"},
		bson.M{"_id": "b-other", "conversation_id": "c-other", "status": "pending"},
	})
	require.NoError(t, err)

	mockPool, err := pgxmock.NewPool()
	require.NoError(t, err)
	mockPool.ExpectBegin()
	mockPool.ExpectExec("SELECT pg_advisory_xact_lock").WithArgs(pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mockPool.ExpectExec(`DELETE FROM projects WHERE`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	repo := &projectRepository{
		pool:        mockPool,
		sb:          newStatementBuilder(),
		convColl:    convColl,
		msgColl:     msgColl,
		pendingColl: pendingColl,
	}

	mockPool.ExpectCommit()
	deletedConvos, deletedMessages, err := repo.HardDeleteCascade(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 2, deletedConvos)
	assert.Equal(t, 4, deletedMessages)
	require.NoError(t, mockPool.ExpectationsWereMet())

	otherConvCount, err := convColl.CountDocuments(ctx, bson.M{"project_id": otherProjectID.String()})
	require.NoError(t, err)
	assert.Equal(t, int64(1), otherConvCount)

	otherMsgCount, err := msgColl.CountDocuments(ctx, bson.M{"conversation_id": "c-other"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), otherMsgCount)

	// Fail-on-revert: the project's own pending batches must be gone (their
	// PII snapshots erased); a batch on another project's conversation must
	// survive. Reverting the pending cascade leaves b1/b2 resident.
	for _, gone := range []string{"b1", "b2"} {
		n, cErr := pendingColl.CountDocuments(ctx, bson.M{"_id": gone})
		require.NoError(t, cErr)
		assert.Equal(t, int64(0), n, "pending batch %s must be deleted by conversation_id $in convIDs", gone)
	}
	otherPendingCount, err := pendingColl.CountDocuments(ctx, bson.M{"_id": "b-other"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), otherPendingCount, "another project's pending batch must survive")

	// Both Mongo deletes must key off the SAME enumerated convIDs set, so the
	// project's own conversations are gone by _id (not merely by project_id).
	for _, gone := range []string{"c1", "c2"} {
		n, cErr := convColl.CountDocuments(ctx, bson.M{"_id": gone})
		require.NoError(t, cErr)
		assert.Equal(t, int64(0), n, "conversation %s should be deleted by _id $in convIDs", gone)
	}
}

// TestProjectRepository_HardDeleteCascade_AbortsOnDecodeError proves the
// fail-on-revert guarantee: a conversation whose _id cannot be decoded as a
// string (a malformed / non-string _id, standing in for any per-document decode
// failure or early cursor termination) makes the whole cascade FATAL. The
// function must abort BEFORE any delete and return an error, leaving every
// conversation and message intact.
//
// On the buggy (pre-fix) code this swallowed the decode error and then deleted
// conversations by project_id — dropping the malformed conversation while its
// messages (keyed by that conversation's _id, never enumerated) were left
// orphaned, and returning nil (success) so nothing retried. Reverting the fix
// turns the assertions below red.
func TestProjectRepository_HardDeleteCascade_AbortsOnDecodeError(t *testing.T) {
	db := setupMongoTestDBForProject(t)
	ctx := context.Background()

	projectID := uuid.New()

	convColl := db.Collection("conversations")
	msgColl := db.Collection("messages")

	// "bad" carries an int64 _id, which fails to decode into the `ID string`
	// cursor struct; "good" is a normal string _id sharing the same project.
	_, err := convColl.InsertMany(ctx, []any{
		bson.M{"_id": int64(1), "project_id": projectID.String()},
		bson.M{"_id": "good", "project_id": projectID.String()},
	})
	require.NoError(t, err)

	_, err = msgColl.InsertMany(ctx, []any{
		bson.M{"_id": "m-bad", "conversation_id": int64(1)},
		bson.M{"_id": "m-good", "conversation_id": "good"},
	})
	require.NoError(t, err)

	// The fix aborts before the Postgres delete, so the project row must NOT be
	// touched. .Maybe() keeps the expectation optional: zero calls (fixed) pass;
	// the buggy path that reaches it (revert) is still answered, letting the
	// orphaning assertions below — not a nil-pool panic — be the failure signal.
	mockPool, err := pgxmock.NewPool()
	require.NoError(t, err)
	mockPool.ExpectBegin()
	mockPool.ExpectExec("SELECT pg_advisory_xact_lock").WithArgs(pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mockPool.ExpectExec(`DELETE FROM projects WHERE`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("DELETE", 1)).
		Maybe()

	repo := &projectRepository{
		pool:        mockPool,
		sb:          newStatementBuilder(),
		convColl:    convColl,
		msgColl:     msgColl,
		pendingColl: db.Collection("pending_tool_calls"),
	}

	mockPool.ExpectRollback()
	deletedConvos, deletedMessages, err := repo.HardDeleteCascade(ctx, projectID)
	require.Error(t, err, "decode error must abort the cascade")
	assert.Equal(t, 0, deletedConvos)
	assert.Equal(t, 0, deletedMessages)

	convCount, err := convColl.CountDocuments(ctx, bson.M{"project_id": projectID.String()})
	require.NoError(t, err)
	assert.Equal(t, int64(2), convCount, "no conversation may be deleted before a clean enumeration")

	msgCount, err := msgColl.CountDocuments(ctx, bson.M{"conversation_id": bson.M{"$in": bson.A{int64(1), "good"}}})
	require.NoError(t, err)
	assert.Equal(t, int64(2), msgCount, "no message may be deleted (and none may be orphaned) before a clean enumeration")
}

func TestProjectLocksSortDeduplicateAndReuseTransaction(t *testing.T) {
	repo, pool := newTestProjectRepoPG(t)
	defer pool.Close()
	first, last := uuid.UUID{1}, uuid.UUID{2}
	pool.ExpectBegin()
	for _, id := range []uuid.UUID{first, last} {
		digest := sha256.Sum256([]byte("project:" + id.String()))
		pool.ExpectExec("SELECT pg_advisory_xact_lock").WithArgs(int64(binary.BigEndian.Uint64(digest[:]))).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	}
	pool.ExpectExec("DELETE FROM projects").WithArgs(last.String()).WillReturnResult(pgxmock.NewResult("DELETE", 1))
	pool.ExpectCommit()
	err := repo.WithProjectLocks(t.Context(), []uuid.UUID{last, first, last}, func(ctx context.Context) error {
		repo.pool = nil
		return repo.Delete(ctx, last)
	})
	require.NoError(t, err)
	require.NoError(t, pool.ExpectationsWereMet())
}
