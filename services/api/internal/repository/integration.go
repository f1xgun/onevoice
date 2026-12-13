package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/domain"
)

type integrationRepository struct {
	pool pgxPool
	sb   squirrel.StatementBuilderType
}

func NewIntegrationRepository(pool pgxPool) domain.IntegrationRepository {
	return &integrationRepository{
		pool: pool,
		sb:   squirrel.StatementBuilder.PlaceholderFormat(squirrel.Dollar),
	}
}

// integrationColumns is the canonical column order shared by every
// integrations SELECT so scanIntegration stays in lockstep with the query.
// wrapped_dek MUST be selected here — DecryptToken needs WrappedDEK from the
// row, so a read path that omits it leaves WrappedDEK nil, silently falls back
// to the legacy key, and fails to decrypt envelope-encrypted tokens.
// key_version / encryption_key_fingerprint MUST be selected here too: Update
// rewrites both columns from the in-memory object, so a read path that omits
// them loads zero/empty and a later read-modify-write (e.g. a metadata or
// external_id heal) clobbers a correctly-rotated row back to key_version 0 and
// an empty fingerprint.
var integrationColumns = []string{
	"id", "business_id", "platform", "status",
	"encrypted_access_token", "encrypted_refresh_token", "encrypted_user_token",
	"external_id", "metadata", "token_expires_at", "user_token_expires_at",
	"created_at", "updated_at",
	"wrapped_dek", "key_version", "encryption_key_fingerprint",
}

// scanIntegration maps one integrations row into a domain.Integration. Shared
// by the QueryRow Get paths and the CollectRows List paths.
//
// key_version and encryption_key_fingerprint are nullable (NULL for legacy rows
// and during the dual-read window), so they scan through pointers and coalesce
// NULL to the zero/empty domain values.
func scanIntegration(row scanner) (domain.Integration, error) {
	var integration domain.Integration
	var keyVersion *int16
	var fingerprint *string
	err := row.Scan(
		&integration.ID,
		&integration.BusinessID,
		&integration.Platform,
		&integration.Status,
		&integration.EncryptedAccessToken,
		&integration.EncryptedRefreshToken,
		&integration.EncryptedUserToken,
		&integration.ExternalID,
		&integration.Metadata,
		&integration.TokenExpiresAt,
		&integration.UserTokenExpiresAt,
		&integration.CreatedAt,
		&integration.UpdatedAt,
		&integration.WrappedDEK,
		&keyVersion,
		&fingerprint,
	)
	if err != nil {
		return integration, err
	}
	if keyVersion != nil {
		integration.KeyVersion = *keyVersion
	}
	if fingerprint != nil {
		integration.EncryptionKeyFingerprint = *fingerprint
	}
	return integration, err
}

func integrationWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if pgErr.ConstraintName == "uq_active_telegram_channel" {
			return domain.ErrIntegrationClaimedByOtherTenant
		}
		return domain.ErrIntegrationExists
	}
	return err
}

func (r *integrationRepository) Create(ctx context.Context, integration *domain.Integration) error {
	return r.insert(ctx, r.pool, integration)
}

func (r *integrationRepository) Replace(ctx context.Context, retireIDs []uuid.UUID, integration *domain.Integration) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin integration replacement: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	now := time.Now()
	seen := make(map[uuid.UUID]bool, len(retireIDs))
	for _, id := range retireIDs {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		if _, err := tx.Exec(ctx, "UPDATE integrations SET deleted_at = $1, updated_at = $1 WHERE id = $2 AND deleted_at IS NULL", now, id); err != nil {
			return fmt.Errorf("retire integration: %w", err)
		}
	}
	if err := r.insert(ctx, tx, integration); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit integration replacement: %w", err)
	}
	return nil
}

func (r *integrationRepository) insert(ctx context.Context, db pgxPool, integration *domain.Integration) error {
	if integration.ID == uuid.Nil {
		integration.ID = uuid.New()
	}
	now := time.Now()
	integration.CreatedAt = now
	integration.UpdatedAt = now

	sql, args, err := r.sb.
		Insert("integrations").
		Columns("id", "business_id", "platform", "status", "encrypted_access_token", "encrypted_refresh_token", "encrypted_user_token", "external_id", "metadata", "token_expires_at", "user_token_expires_at", "created_at", "updated_at", "wrapped_dek", "key_version", "encryption_key_fingerprint").
		Values(integration.ID, integration.BusinessID, integration.Platform, integration.Status, integration.EncryptedAccessToken, integration.EncryptedRefreshToken, integration.EncryptedUserToken, integration.ExternalID, integration.Metadata, integration.TokenExpiresAt, integration.UserTokenExpiresAt, integration.CreatedAt, integration.UpdatedAt, integration.WrappedDEK, integration.KeyVersion, integration.EncryptionKeyFingerprint).
		ToSql()
	if err != nil {
		return fmt.Errorf("build insert: %w", err)
	}

	_, err = db.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("insert integration: %w", integrationWriteError(err))
	}

	return nil
}

func (r *integrationRepository) activeQuery() squirrel.SelectBuilder {
	return r.sb.
		Select(integrationColumns...).
		From("integrations").
		Where(squirrel.Eq{"deleted_at": nil})
}

func (r *integrationRepository) GetByID(ctx context.Context, id uuid.UUID) (*domain.Integration, error) {
	return r.getByID(ctx, r.pool, id)
}

func (r *integrationRepository) GetByIDInTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*domain.Integration, error) {
	return r.getByID(ctx, tx, id)
}

func (r *integrationRepository) getByID(ctx context.Context, db pgxPool, id uuid.UUID) (*domain.Integration, error) {
	sql, args, err := r.activeQuery().
		Where(squirrel.Eq{"id": id}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}

	integration, err := scanIntegration(db.QueryRow(ctx, sql, args...))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrIntegrationNotFound
		}
		return nil, fmt.Errorf("query integration: %w", err)
	}

	return &integration, nil
}

func (r *integrationRepository) GetByBusinessAndPlatform(ctx context.Context, businessID uuid.UUID, platform string) (*domain.Integration, error) {
	sql, args, err := r.activeQuery().
		Where(squirrel.Eq{
			"business_id": businessID,
			"platform":    platform,
		}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}

	integration, err := scanIntegration(r.pool.QueryRow(ctx, sql, args...))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrIntegrationNotFound
		}
		return nil, fmt.Errorf("query integration: %w", err)
	}

	return &integration, nil
}

func (r *integrationRepository) ListByBusinessID(ctx context.Context, businessID uuid.UUID) ([]domain.Integration, error) {
	sql, args, err := r.activeQuery().
		Where(squirrel.Eq{"business_id": businessID}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query integrations: %w", err)
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Integration, error) {
		return scanIntegration(row)
	})
}

// Update persists the mutable columns of an active integration. The WHERE
// guards on deleted_at IS NULL like the rest of the repo, so a soft-deleted
// (or absent) row affects zero rows and returns ErrIntegrationNotFound rather
// than resurrecting a tombstoned integration via a stale object.
func (r *integrationRepository) Update(ctx context.Context, integration *domain.Integration) error {
	return r.update(ctx, r.pool, integration)
}

func (r *integrationRepository) UpdateInTx(ctx context.Context, tx pgx.Tx, integration *domain.Integration) error {
	return r.update(ctx, tx, integration)
}

func (r *integrationRepository) update(ctx context.Context, db pgxPool, integration *domain.Integration) error {
	integration.UpdatedAt = time.Now()

	sql, args, err := r.sb.
		Update("integrations").
		Set("status", integration.Status).
		Set("encrypted_access_token", integration.EncryptedAccessToken).
		Set("encrypted_refresh_token", integration.EncryptedRefreshToken).
		Set("encrypted_user_token", integration.EncryptedUserToken).
		Set("external_id", integration.ExternalID).
		Set("metadata", integration.Metadata).
		Set("token_expires_at", integration.TokenExpiresAt).
		Set("user_token_expires_at", integration.UserTokenExpiresAt).
		Set("wrapped_dek", integration.WrappedDEK).
		Set("key_version", integration.KeyVersion).
		Set("encryption_key_fingerprint", integration.EncryptionKeyFingerprint).
		Set("updated_at", integration.UpdatedAt).
		Where(squirrel.Eq{"id": integration.ID, "deleted_at": nil}).
		ToSql()
	if err != nil {
		return fmt.Errorf("build update: %w", err)
	}

	cmdTag, err := db.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("update integration: %w", err)
	}

	if cmdTag.RowsAffected() == 0 {
		return domain.ErrIntegrationNotFound
	}

	return nil
}

// UpdateMetadata writes only the metadata column of an active integration. The
// targeted single-column UPDATE never touches status, token, or envelope
// columns, so it cannot revert a concurrent status flip the way a full-row
// read-modify-write Update would. The deleted_at IS NULL guard means a
// soft-deleted (or absent) row affects zero rows and returns
// ErrIntegrationNotFound.
func (r *integrationRepository) UpdateMetadata(ctx context.Context, id uuid.UUID, metadata map[string]interface{}) error {
	sql, args, err := r.sb.
		Update("integrations").
		Set("metadata", metadata).
		Set("updated_at", time.Now()).
		Where(squirrel.Eq{"id": id, "deleted_at": nil}).
		ToSql()
	if err != nil {
		return fmt.Errorf("build update metadata: %w", err)
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("update integration metadata: %w", err)
	}

	if cmdTag.RowsAffected() == 0 {
		return domain.ErrIntegrationNotFound
	}

	return nil
}

// SetMetadataKeys writes only the supplied metadata sub-keys via a chained
// server-side jsonb_set, leaving every other key in the metadata JSONB
// untouched. Each value is marshaled to its own JSONB bind and the jsonb_set
// calls are chained, so two writers of DIFFERENT sub-keys cannot clobber each
// other: there is no whole-map read-modify-write window. This is the write path
// for the connection-health verdict (sub-key connection_health), which the
// proactive health worker now stamps on every active Telegram/VK/Yandex row —
// rows that also carry connect-critical keys (telegram_user_id, channel_title,
// access_verified) written by concurrent connect/owner-bind flows. A whole-map
// UpdateMetadata built from a stale snapshot could silently revert those; this
// targeted write cannot. RowsAffected==0 (missing or soft-deleted row) maps to
// ErrIntegrationNotFound.
func (r *integrationRepository) SetMetadataKeys(ctx context.Context, id uuid.UUID, keys map[string]interface{}) error {
	if len(keys) == 0 {
		return nil
	}

	expr := "coalesce(metadata, '{}'::jsonb)"
	args := []any{id}
	for key, val := range keys {
		blob, err := json.Marshal(val)
		if err != nil {
			return fmt.Errorf("marshal metadata key %q: %w", key, err)
		}
		args = append(args, string(blob))
		expr = fmt.Sprintf("jsonb_set(%s, '{%s}', $%d::jsonb)", expr, quoteJSONBPathKey(key), len(args))
	}

	sql := fmt.Sprintf(
		"UPDATE integrations SET metadata = %s, updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL",
		expr,
	)

	// Both the checker and legacy nudge cleanup send a single health patch.
	// Compare the probe timestamps in the UPDATE, after any competing writer.
	_, health := keys["connection_health"]
	guardHealth := health && len(keys) == 1
	if guardHealth {
		sql += ` AND COALESCE((metadata->'connection_health'->>'checked_at')::timestamptz, '-infinity'::timestamptz)
			<= COALESCE(($2::jsonb->>'checked_at')::timestamptz, '-infinity'::timestamptz)`
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("set integration metadata keys: %w", err)
	}
	if guardHealth && cmdTag.RowsAffected() == 0 {
		var exists bool
		if err := r.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM integrations WHERE id = $1 AND deleted_at IS NULL)", id).Scan(&exists); err != nil {
			return fmt.Errorf("check stale integration health: %w", err)
		}
		if exists {
			return nil
		}
	}
	if cmdTag.RowsAffected() == 0 {
		return domain.ErrIntegrationNotFound
	}
	return nil
}

// UpdateExternalID writes only the external_id column of an active integration.
// The targeted single-column UPDATE never touches status, token, or envelope
// columns, so it cannot revert a concurrent status flip the way a full-row
// read-modify-write Update would. The deleted_at IS NULL guard means a
// soft-deleted (or absent) row affects zero rows and returns
// ErrIntegrationNotFound.
func (r *integrationRepository) UpdateExternalID(ctx context.Context, id uuid.UUID, externalID string) error {
	sql, args, err := r.sb.
		Update("integrations").
		Set("external_id", externalID).
		Set("updated_at", time.Now()).
		Where(squirrel.Eq{"id": id, "deleted_at": nil}).
		ToSql()
	if err != nil {
		return fmt.Errorf("build update external_id: %w", err)
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("update integration external_id: %w", integrationWriteError(err))
	}

	if cmdTag.RowsAffected() == 0 {
		return domain.ErrIntegrationNotFound
	}

	return nil
}

func (r *integrationRepository) Delete(ctx context.Context, id uuid.UUID) error {
	sql, args, err := r.sb.
		Delete("integrations").
		Where(squirrel.Eq{"id": id}).
		ToSql()
	if err != nil {
		return fmt.Errorf("build delete: %w", err)
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("delete integration: %w", err)
	}

	if cmdTag.RowsAffected() == 0 {
		return domain.ErrIntegrationNotFound
	}

	return nil
}

// SoftDelete marks an integration as deleted by stamping deleted_at; reads
// through activeQuery() then treat it as not-found. Idempotent re-delete is a
// no-op that returns ErrIntegrationNotFound.
func (r *integrationRepository) SoftDelete(ctx context.Context, id uuid.UUID) error {
	now := time.Now()
	sql, args, err := r.sb.
		Update("integrations").
		Set("deleted_at", now).
		Set("updated_at", now).
		Where(squirrel.And{
			squirrel.Eq{"id": id},
			squirrel.Eq{"deleted_at": nil},
		}).
		ToSql()
	if err != nil {
		return fmt.Errorf("build soft-delete: %w", err)
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("soft-delete integration: %w", err)
	}

	if cmdTag.RowsAffected() == 0 {
		return domain.ErrIntegrationNotFound
	}

	return nil
}

// DeleteOlderThan hard-deletes soft-deleted integrations whose tombstone is
// older than cutoff; it is the retention purge path and intentionally bypasses
// activeQuery(). Returns the number of rows removed.
func (r *integrationRepository) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	sql, args, err := r.sb.
		Delete("integrations").
		Where(squirrel.And{
			squirrel.NotEq{"deleted_at": nil},
			squirrel.Lt{"deleted_at": cutoff},
		}).
		ToSql()
	if err != nil {
		return 0, fmt.Errorf("build purge: %w", err)
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("purge integrations: %w", err)
	}

	return cmdTag.RowsAffected(), nil
}

// MarkTokenExpired flips matching active, non-deleted integrations to
// token_expired and returns the rows affected. When externalID is non-empty the
// flip is scoped to that one integration; an empty externalID flips every active
// integration for (businessID, platform). Zero rows is a benign no-op (nothing
// active to flip, or already flipped).
//
// The externalID is derived from raw LLM-supplied tool arguments, which the
// agents normalize before use (Telegram resolves an empty/business-name id to
// the integration's stored id; VK rewrites "123" → "-123"). When the supplied
// form differs from the stored external_id the scoped flip matches zero rows,
// so a non-empty externalID that affects nothing AND matches no stored
// integration is treated as an id-form mismatch and falls back to the
// platform-wide flip, ensuring the genuinely-broken integration is still
// flipped. The existence check guards that fallback: if the supplied id DOES
// match a stored integration that simply was not active (already
// expired/disconnected), zero rows is returned WITHOUT falling back, otherwise
// the fallback would collateral-flip a healthy sibling integration.
func (r *integrationRepository) MarkTokenExpired(ctx context.Context, businessID uuid.UUID, platform, externalID string) (int64, error) {
	affected, err := r.markTokenExpiredWhere(ctx, businessID, platform, externalID)
	if err != nil {
		return 0, err
	}
	if affected > 0 || externalID == "" || platform == a2a.AgentGoogleBusiness {
		return affected, nil
	}

	exists, err := r.integrationExists(ctx, businessID, platform, externalID)
	if err != nil {
		return 0, err
	}
	if exists {
		return 0, nil
	}

	return r.markTokenExpiredWhere(ctx, businessID, platform, "")
}

// markTokenExpiredWhere runs the token_expired UPDATE scoped to (businessID,
// platform), narrowing to external_id when non-empty, and returns the rows
// affected. It is the single source of the flip SQL shared by both the scoped
// attempt and the platform-wide fallback.
func (r *integrationRepository) markTokenExpiredWhere(ctx context.Context, businessID uuid.UUID, platform, externalID string) (int64, error) {
	where := squirrel.Eq{
		"business_id": businessID,
		"platform":    platform,
		"status":      domain.IntegrationStatusActive,
		"deleted_at":  nil,
	}
	query := r.sb.Update("integrations")
	if platform == a2a.AgentGoogleBusiness && strings.HasPrefix(externalID, "accounts/") {
		query = query.Where("(external_id = ? OR (external_id LIKE 'locations/%' AND rtrim(metadata->>'account_id', '/') || '/' || external_id = ?))", externalID, externalID)
	} else if externalID != "" {
		where["external_id"] = externalID
	}

	sql, args, err := query.
		Set("status", domain.IntegrationStatusTokenExpired).
		Set("updated_at", time.Now()).
		Where(where).
		ToSql()
	if err != nil {
		return 0, fmt.Errorf("build mark-token-expired: %w", err)
	}

	cmdTag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("mark token expired: %w", err)
	}

	return cmdTag.RowsAffected(), nil
}

// integrationExists reports whether any non-deleted integration row exists for
// (businessID, platform, externalID), regardless of status. It distinguishes an
// id that maps to a present-but-inactive integration (no fallback) from an id
// that maps to nothing (fall back to the platform-wide flip).
func (r *integrationRepository) integrationExists(ctx context.Context, businessID uuid.UUID, platform, externalID string) (bool, error) {
	inner := r.sb.
		Select("1").
		From("integrations").
		Where(squirrel.Eq{
			"business_id": businessID,
			"platform":    platform,
			"external_id": externalID,
			"deleted_at":  nil,
		})
	innerSQL, innerArgs, err := inner.ToSql()
	if err != nil {
		return false, fmt.Errorf("build integration-exists inner: %w", err)
	}

	sql, args, err := r.sb.
		Select(fmt.Sprintf("EXISTS(%s)", innerSQL)).
		ToSql()
	if err != nil {
		return false, fmt.Errorf("build integration-exists: %w", err)
	}

	var exists bool
	if err := r.pool.QueryRow(ctx, sql, append(args, innerArgs...)...).Scan(&exists); err != nil {
		return false, fmt.Errorf("integration exists: %w", err)
	}
	return exists, nil
}

func (r *integrationRepository) ListByBusinessAndPlatform(ctx context.Context, businessID uuid.UUID, platform string) ([]domain.Integration, error) {
	sql, args, err := r.activeQuery().
		Where(squirrel.Eq{"business_id": businessID, "platform": platform}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query integrations: %w", err)
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Integration, error) {
		return scanIntegration(row)
	})
}

func (r *integrationRepository) ListAllActiveByPlatforms(ctx context.Context, platforms []string) ([]domain.Integration, error) {
	sql, args, err := r.activeQuery().
		Where(ActiveIntegrationStatusEq()).
		Where(squirrel.Eq{"platform": platforms}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query integrations: %w", err)
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Integration, error) {
		return scanIntegration(row)
	})
}

func (r *integrationRepository) GetByBusinessPlatformExternal(ctx context.Context, businessID uuid.UUID, platform, externalID string) (*domain.Integration, error) {
	sql, args, err := r.activeQuery().
		Where(squirrel.Eq{"business_id": businessID, "platform": platform, "external_id": externalID}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}

	integration, err := scanIntegration(r.pool.QueryRow(ctx, sql, args...))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrIntegrationNotFound
		}
		return nil, fmt.Errorf("query integration: %w", err)
	}
	return &integration, nil
}

func (r *integrationRepository) GetActiveByPlatformExternal(ctx context.Context, platform, externalID string) (*domain.Integration, error) {
	query := r.activeQuery().Where(ActiveIntegrationStatusEq()).Where(squirrel.Eq{"platform": platform})
	if platform == a2a.AgentTelegram && strings.HasPrefix(externalID, "@") {
		// Existing case variants may already be held by two businesses. Fail
		// closed on ambiguous ownership instead of selecting an arbitrary row.
		query = query.Where("LOWER(BTRIM(external_id)) = LOWER(?)", externalID).Limit(2)
	} else {
		query = query.Where(squirrel.Eq{"external_id": externalID}).Limit(1)
	}
	sql, args, err := query.ToSql()
	if err != nil {
		return nil, fmt.Errorf("build select: %w", err)
	}
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query integration: %w", err)
	}
	integration, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (domain.Integration, error) { return scanIntegration(row) })
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, domain.ErrIntegrationNotFound
	case errors.Is(err, pgx.ErrTooManyRows):
		return nil, domain.ErrIntegrationClaimedByOtherTenant
	case err != nil:
		return nil, fmt.Errorf("scan integration: %w", err)
	}
	return &integration, nil
}

func (r *integrationRepository) CountIntegrationsWithDifferentFingerprint(ctx context.Context, currentFP string) (int, error) {
	const q = `SELECT count(*) FROM integrations
	           WHERE encryption_key_fingerprint IS NOT NULL
	             AND encryption_key_fingerprint <> $1
	             AND deleted_at IS NULL`
	var n int
	if err := r.pool.QueryRow(ctx, q, currentFP).Scan(&n); err != nil {
		return 0, fmt.Errorf("repo: count fingerprint mismatch: %w", err)
	}
	return n, nil
}

func (r *integrationRepository) SelectForRekey(ctx context.Context, tx pgx.Tx, targetVersion int16, limit int) ([]domain.Integration, error) {
	const q = `
		SELECT id, business_id, platform, external_id,
		       encrypted_access_token, encrypted_refresh_token, encrypted_user_token,
		       wrapped_dek, key_version, encryption_key_fingerprint
		FROM integrations
		WHERE (wrapped_dek IS NULL OR key_version < $1)
		  AND deleted_at IS NULL
		ORDER BY id
		LIMIT $2
		FOR UPDATE SKIP LOCKED`
	rows, err := tx.Query(ctx, q, targetVersion, limit)
	if err != nil {
		return nil, fmt.Errorf("repo: select for rekey: %w", err)
	}
	defer rows.Close()

	var out []domain.Integration
	for rows.Next() {
		var i domain.Integration
		var keyVersion *int16
		var fp *string
		if err := rows.Scan(
			&i.ID, &i.BusinessID, &i.Platform, &i.ExternalID,
			&i.EncryptedAccessToken, &i.EncryptedRefreshToken, &i.EncryptedUserToken,
			&i.WrappedDEK, &keyVersion, &fp,
		); err != nil {
			return nil, fmt.Errorf("repo: scan for rekey: %w", err)
		}
		if keyVersion != nil {
			i.KeyVersion = *keyVersion
		}
		if fp != nil {
			i.EncryptionKeyFingerprint = *fp
		}
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("repo: rows err for rekey: %w", err)
	}
	return out, nil
}

func (r *integrationRepository) UpdateEnvelopeFieldsTx(ctx context.Context, tx pgx.Tx, i domain.Integration) error {
	const q = `
		UPDATE integrations
		SET encrypted_access_token = $1,
		    encrypted_refresh_token = $2,
		    encrypted_user_token = $3,
		    wrapped_dek = $4,
		    key_version = $5,
		    encryption_key_fingerprint = $6,
		    updated_at = NOW()
		WHERE id = $7`
	ct, err := tx.Exec(ctx, q,
		i.EncryptedAccessToken,
		i.EncryptedRefreshToken,
		i.EncryptedUserToken,
		i.WrappedDEK,
		i.KeyVersion,
		i.EncryptionKeyFingerprint,
		i.ID,
	)
	if err != nil {
		return fmt.Errorf("repo: update envelope: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("repo: update envelope: no rows affected for id=%s", i.ID)
	}
	return nil
}

func (r *integrationRepository) CountRekeyRemaining(ctx context.Context, targetVersion int16) (int, error) {
	const q = `SELECT count(*) FROM integrations
	           WHERE (wrapped_dek IS NULL OR key_version < $1)
	             AND deleted_at IS NULL`
	var n int
	if err := r.pool.QueryRow(ctx, q, targetVersion).Scan(&n); err != nil {
		return 0, fmt.Errorf("repo: count rekey remaining: %w", err)
	}
	return n, nil
}
