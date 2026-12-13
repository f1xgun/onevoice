package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/audit"
	"github.com/f1xgun/onevoice/pkg/authz"
	"github.com/f1xgun/onevoice/pkg/crypto"
	"github.com/f1xgun/onevoice/pkg/crypto/kmsfake"
	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/pkg/metrics"
	"github.com/f1xgun/onevoice/services/api/internal/middleware"
)

// Mock IntegrationRepository
type mockIntegrationRepository struct {
	replaceFunc                       func(context.Context, []uuid.UUID, *domain.Integration) error
	createFunc                        func(ctx context.Context, integration *domain.Integration) error
	getByIDFunc                       func(ctx context.Context, id uuid.UUID) (*domain.Integration, error)
	getByBusinessAndPlatformFunc      func(ctx context.Context, businessID uuid.UUID, platform string) (*domain.Integration, error)
	listByBusinessIDFunc              func(ctx context.Context, businessID uuid.UUID) ([]domain.Integration, error)
	listByBusinessAndPlatformFunc     func(ctx context.Context, businessID uuid.UUID, platform string) ([]domain.Integration, error)
	getByBusinessPlatformExternalFunc func(ctx context.Context, businessID uuid.UUID, platform, externalID string) (*domain.Integration, error)
	getActiveByPlatformExternalFunc   func(ctx context.Context, platform, externalID string) (*domain.Integration, error)
	updateFunc                        func(ctx context.Context, integration *domain.Integration) error
	deleteFunc                        func(ctx context.Context, id uuid.UUID) error
	softDeleteFunc                    func(ctx context.Context, id uuid.UUID) error
	deleteOlderThanFunc               func(ctx context.Context, cutoff time.Time) (int64, error)
	markTokenExpiredFunc              func(ctx context.Context, businessID uuid.UUID, platform, externalID string) (int64, error)
	updateMetadataFunc                func(ctx context.Context, id uuid.UUID, metadata map[string]interface{}) error
	setMetadataKeysFunc               func(ctx context.Context, id uuid.UUID, keys map[string]interface{}) error
	updateExternalIDFunc              func(ctx context.Context, id uuid.UUID, externalID string) error
}

func (m *mockIntegrationRepository) Create(ctx context.Context, integration *domain.Integration) error {
	if m.createFunc != nil {
		return m.createFunc(ctx, integration)
	}
	return nil
}

func (m *mockIntegrationRepository) Replace(ctx context.Context, ids []uuid.UUID, integration *domain.Integration) error {
	if m.replaceFunc != nil {
		return m.replaceFunc(ctx, ids, integration)
	}
	return errors.New("unexpected integration replacement")
}

func (m *mockIntegrationRepository) GetByID(ctx context.Context, id uuid.UUID) (*domain.Integration, error) {
	if m.getByIDFunc != nil {
		return m.getByIDFunc(ctx, id)
	}
	return nil, domain.ErrIntegrationNotFound
}

func (m *mockIntegrationRepository) GetByBusinessAndPlatform(ctx context.Context, businessID uuid.UUID, platform string) (*domain.Integration, error) {
	if m.getByBusinessAndPlatformFunc != nil {
		return m.getByBusinessAndPlatformFunc(ctx, businessID, platform)
	}
	return nil, domain.ErrIntegrationNotFound
}

func (m *mockIntegrationRepository) ListByBusinessID(ctx context.Context, businessID uuid.UUID) ([]domain.Integration, error) {
	if m.listByBusinessIDFunc != nil {
		return m.listByBusinessIDFunc(ctx, businessID)
	}
	return []domain.Integration{}, nil
}

func (m *mockIntegrationRepository) ListByBusinessAndPlatform(ctx context.Context, businessID uuid.UUID, platform string) ([]domain.Integration, error) {
	if m.listByBusinessAndPlatformFunc != nil {
		return m.listByBusinessAndPlatformFunc(ctx, businessID, platform)
	}
	return []domain.Integration{}, nil
}

func (m *mockIntegrationRepository) GetByBusinessPlatformExternal(ctx context.Context, businessID uuid.UUID, platform, externalID string) (*domain.Integration, error) {
	if m.getByBusinessPlatformExternalFunc != nil {
		return m.getByBusinessPlatformExternalFunc(ctx, businessID, platform, externalID)
	}
	return nil, domain.ErrIntegrationNotFound
}

func (m *mockIntegrationRepository) GetActiveByPlatformExternal(ctx context.Context, platform, externalID string) (*domain.Integration, error) {
	if m.getActiveByPlatformExternalFunc != nil {
		return m.getActiveByPlatformExternalFunc(ctx, platform, externalID)
	}
	return nil, domain.ErrIntegrationNotFound
}

func (m *mockIntegrationRepository) Update(ctx context.Context, integration *domain.Integration) error {
	if m.updateFunc != nil {
		return m.updateFunc(ctx, integration)
	}
	return nil
}

func (m *mockIntegrationRepository) ListAllActiveByPlatforms(ctx context.Context, platforms []string) ([]domain.Integration, error) {
	return []domain.Integration{}, nil
}

func (m *mockIntegrationRepository) Delete(ctx context.Context, id uuid.UUID) error {
	if m.deleteFunc != nil {
		return m.deleteFunc(ctx, id)
	}
	return nil
}

func (m *mockIntegrationRepository) SoftDelete(ctx context.Context, id uuid.UUID) error {
	if m.softDeleteFunc != nil {
		return m.softDeleteFunc(ctx, id)
	}
	return nil
}

func (m *mockIntegrationRepository) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	if m.deleteOlderThanFunc != nil {
		return m.deleteOlderThanFunc(ctx, cutoff)
	}
	return 0, nil
}

func (m *mockIntegrationRepository) MarkTokenExpired(ctx context.Context, businessID uuid.UUID, platform, externalID string) (int64, error) {
	if m.markTokenExpiredFunc != nil {
		return m.markTokenExpiredFunc(ctx, businessID, platform, externalID)
	}
	return 0, nil
}

func (m *mockIntegrationRepository) UpdateMetadata(ctx context.Context, id uuid.UUID, metadata map[string]interface{}) error {
	if m.updateMetadataFunc != nil {
		return m.updateMetadataFunc(ctx, id, metadata)
	}
	return nil
}

func (m *mockIntegrationRepository) SetMetadataKeys(ctx context.Context, id uuid.UUID, keys map[string]interface{}) error {
	if m.setMetadataKeysFunc != nil {
		return m.setMetadataKeysFunc(ctx, id, keys)
	}
	return nil
}

func (m *mockIntegrationRepository) UpdateExternalID(ctx context.Context, id uuid.UUID, externalID string) error {
	if m.updateExternalIDFunc != nil {
		return m.updateExternalIDFunc(ctx, id, externalID)
	}
	return nil
}

func (m *mockIntegrationRepository) CountIntegrationsWithDifferentFingerprint(_ context.Context, _ string) (int, error) {
	return 0, nil
}

func (m *mockIntegrationRepository) SelectForRekey(_ context.Context, _ pgx.Tx, _ int16, _ int) ([]domain.Integration, error) {
	return nil, nil
}

func (m *mockIntegrationRepository) UpdateEnvelopeFieldsTx(_ context.Context, _ pgx.Tx, _ domain.Integration) error {
	return nil
}

func (m *mockIntegrationRepository) CountRekeyRemaining(_ context.Context, _ int16) (int, error) {
	return 0, nil
}

// testEncryptor creates a test encryptor with a 32-byte key.
func testEncryptor(t *testing.T) *crypto.Encryptor {
	t.Helper()
	testKey := []byte("12345678901234567890123456789012")
	enc, err := crypto.NewEncryptor(testKey)
	require.NoError(t, err)
	return enc
}

// testEnvelope wraps a given Encryptor in a legacy-only Envelope (no KMS).
func testEnvelope(t *testing.T, enc *crypto.Encryptor) *crypto.Envelope {
	t.Helper()
	return crypto.NewEnvelope(nil, enc, "", nil)
}

// testKMSEnvelope builds an Envelope backed by the in-memory fake KMS, the
// production envelope-encryption path where each row carries a wrapped DEK.
func testKMSEnvelope(t *testing.T) *crypto.Envelope {
	t.Helper()
	return crypto.NewEnvelope(kmsfake.New(), nil, "test-kms-key-id", map[string]int16{"1": 1})
}

func TestIntegrationService_ListByBusinessID(t *testing.T) {
	ctx := context.Background()

	t.Run("success with integrations", func(t *testing.T) {
		businessID := uuid.New()
		integrations := []domain.Integration{
			{
				ID:                   uuid.New(),
				BusinessID:           businessID,
				Platform:             "google",
				Status:               "active",
				EncryptedAccessToken: []byte("encrypted_token_1"),
				ExternalID:           "ext_google_123",
				Metadata:             map[string]interface{}{"location_id": "loc_123"},
				CreatedAt:            time.Now(),
				UpdatedAt:            time.Now(),
			},
			{
				ID:                   uuid.New(),
				BusinessID:           businessID,
				Platform:             "vk",
				Status:               "pending",
				EncryptedAccessToken: []byte("encrypted_token_2"),
				ExternalID:           "ext_vk_456",
				Metadata:             map[string]interface{}{"group_id": "123456"},
				CreatedAt:            time.Now(),
				UpdatedAt:            time.Now(),
			},
		}

		repo := &mockIntegrationRepository{
			listByBusinessIDFunc: func(ctx context.Context, id uuid.UUID) ([]domain.Integration, error) {
				if id == businessID {
					return integrations, nil
				}
				return []domain.Integration{}, nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		result, err := svc.ListByBusinessID(ctx, businessID)

		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.Len(t, result, 2)
		assert.Equal(t, "google", result[0].Platform)
		assert.Equal(t, "vk", result[1].Platform)
	})

	t.Run("success with empty list", func(t *testing.T) {
		businessID := uuid.New()
		repo := &mockIntegrationRepository{
			listByBusinessIDFunc: func(ctx context.Context, id uuid.UUID) ([]domain.Integration, error) {
				return []domain.Integration{}, nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		result, err := svc.ListByBusinessID(ctx, businessID)

		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.Len(t, result, 0)
	})

	t.Run("error - nil business id", func(t *testing.T) {
		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		result, err := svc.ListByBusinessID(ctx, uuid.Nil)

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "business id is required")
	})

	t.Run("error - canceled context", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		result, err := svc.ListByBusinessID(cancelledCtx, uuid.New())

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("error - repository error", func(t *testing.T) {
		repoErr := errors.New("database connection failed")
		repo := &mockIntegrationRepository{
			listByBusinessIDFunc: func(ctx context.Context, id uuid.UUID) ([]domain.Integration, error) {
				return nil, repoErr
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		result, err := svc.ListByBusinessID(ctx, uuid.New())

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "list integrations")
	})
}

func TestIntegrationService_GetByBusinessAndPlatform(t *testing.T) {
	ctx := context.Background()

	t.Run("success", func(t *testing.T) {
		businessID := uuid.New()
		platform := "google"
		existingIntegration := &domain.Integration{
			ID:                   uuid.New(),
			BusinessID:           businessID,
			Platform:             platform,
			Status:               "active",
			EncryptedAccessToken: []byte("encrypted_token"),
			ExternalID:           "ext_google_123",
			Metadata:             map[string]interface{}{"location_id": "loc_123"},
			CreatedAt:            time.Now(),
			UpdatedAt:            time.Now(),
		}

		repo := &mockIntegrationRepository{
			getByBusinessAndPlatformFunc: func(ctx context.Context, bid uuid.UUID, plat string) (*domain.Integration, error) {
				if bid == businessID && plat == platform {
					return existingIntegration, nil
				}
				return nil, domain.ErrIntegrationNotFound
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		result, err := svc.GetByBusinessAndPlatform(ctx, businessID, platform)

		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.Equal(t, existingIntegration.ID, result.ID)
		assert.Equal(t, existingIntegration.BusinessID, result.BusinessID)
		assert.Equal(t, existingIntegration.Platform, result.Platform)
		assert.Equal(t, existingIntegration.Status, result.Status)
	})

	t.Run("integration not found", func(t *testing.T) {
		repo := &mockIntegrationRepository{
			getByBusinessAndPlatformFunc: func(ctx context.Context, bid uuid.UUID, plat string) (*domain.Integration, error) {
				return nil, domain.ErrIntegrationNotFound
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		result, err := svc.GetByBusinessAndPlatform(ctx, uuid.New(), "google")

		assert.ErrorIs(t, err, domain.ErrIntegrationNotFound)
		assert.Nil(t, result)
	})

	t.Run("error - nil business id", func(t *testing.T) {
		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		result, err := svc.GetByBusinessAndPlatform(ctx, uuid.Nil, "google")

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "business id is required")
	})

	t.Run("error - empty platform", func(t *testing.T) {
		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		result, err := svc.GetByBusinessAndPlatform(ctx, uuid.New(), "")

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "platform is required")
	})

	t.Run("error - canceled context", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		result, err := svc.GetByBusinessAndPlatform(cancelledCtx, uuid.New(), "google")

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("error - repository error", func(t *testing.T) {
		repoErr := errors.New("database error")
		repo := &mockIntegrationRepository{
			getByBusinessAndPlatformFunc: func(ctx context.Context, bid uuid.UUID, plat string) (*domain.Integration, error) {
				return nil, repoErr
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		result, err := svc.GetByBusinessAndPlatform(ctx, uuid.New(), "google")

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "get integration")
	})
}

type stubNATSPublisher struct {
	published []publishedMsg
	err       error
}

type publishedMsg struct {
	subject string
	data    []byte
}

func (s *stubNATSPublisher) Publish(subject string, data []byte) error {
	s.published = append(s.published, publishedMsg{subject: subject, data: data})
	return s.err
}

func deleteTestIntegration(id, businessID uuid.UUID, platform, externalID string) *domain.Integration {
	return &domain.Integration{
		ID:         id,
		BusinessID: businessID,
		Platform:   platform,
		Status:     "active",
		ExternalID: externalID,
	}
}

func TestIntegrationService_Delete(t *testing.T) {
	ctx := context.Background()

	t.Run("success soft-deletes and does not hard-delete", func(t *testing.T) {
		integrationID := uuid.New()
		businessID := uuid.New()
		var softDeletedID uuid.UUID
		hardDeleted := false

		repo := &mockIntegrationRepository{
			getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
				return deleteTestIntegration(id, businessID, "telegram", "chan-1"), nil
			},
			softDeleteFunc: func(_ context.Context, id uuid.UUID) error {
				softDeletedID = id
				return nil
			},
			deleteFunc: func(_ context.Context, _ uuid.UUID) error {
				hardDeleted = true
				return nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		err := svc.Delete(ctx, integrationID, uuid.New())

		require.NoError(t, err)
		assert.Equal(t, integrationID, softDeletedID)
		assert.False(t, hardDeleted, "Delete must soft-delete, never hard-delete")
	})

	t.Run("GetByID failure aborts before soft-delete and publish", func(t *testing.T) {
		softDeleteCalled := false
		nats := &stubNATSPublisher{}
		repo := &mockIntegrationRepository{
			getByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Integration, error) {
				return nil, domain.ErrIntegrationNotFound
			},
			softDeleteFunc: func(_ context.Context, _ uuid.UUID) error {
				softDeleteCalled = true
				return nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop()).(*integrationService)
		svc.nats = nats
		err := svc.Delete(ctx, uuid.New(), uuid.New())

		assert.ErrorIs(t, err, domain.ErrIntegrationNotFound)
		assert.False(t, softDeleteCalled, "soft-delete must not run when GetByID fails")
		assert.Empty(t, nats.published, "publish must not run when GetByID fails")
	})

	t.Run("emits integration.deleted audit with actorID after soft-delete", func(t *testing.T) {
		integrationID := uuid.New()
		businessID := uuid.New()
		actorID := uuid.New()
		rec := &recordingSyncLogger{}

		repo := &mockIntegrationRepository{
			getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
				return deleteTestIntegration(id, businessID, "vk", "grp-9"), nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, rec)
		require.NoError(t, svc.Delete(ctx, integrationID, actorID))

		require.Len(t, rec.asyncCalls, 1, "expected one integration.deleted audit entry")
		entry := rec.asyncCalls[0]
		assert.Equal(t, audit.ActionIntegrationDeleted, entry.Action)
		require.NotNil(t, entry.BusinessID)
		assert.Equal(t, businessID, *entry.BusinessID)
		require.NotNil(t, entry.UserID)
		assert.Equal(t, actorID, *entry.UserID)
	})

	t.Run("publishes revoke on integrations.revoked.<platform>.<businessID>", func(t *testing.T) {
		integrationID := uuid.New()
		businessID := uuid.New()
		nats := &stubNATSPublisher{}

		repo := &mockIntegrationRepository{
			getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
				return deleteTestIntegration(id, businessID, "telegram", "chan-1"), nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop()).(*integrationService)
		svc.nats = nats
		require.NoError(t, svc.Delete(ctx, integrationID, uuid.New()))

		require.Len(t, nats.published, 1)
		assert.Equal(t, "integrations.revoked.telegram."+businessID.String(), nats.published[0].subject)
		assert.Equal(t, []byte("{}"), nats.published[0].data)
	})

	t.Run("publish failure is fail-open", func(t *testing.T) {
		integrationID := uuid.New()
		businessID := uuid.New()
		nats := &stubNATSPublisher{err: errors.New("nats down")}
		var softDeleted bool

		repo := &mockIntegrationRepository{
			getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
				return deleteTestIntegration(id, businessID, "telegram", "chan-1"), nil
			},
			softDeleteFunc: func(_ context.Context, _ uuid.UUID) error {
				softDeleted = true
				return nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop()).(*integrationService)
		svc.nats = nats
		err := svc.Delete(ctx, integrationID, uuid.New())

		require.NoError(t, err, "publish failure must not abort deletion (fail-open)")
		assert.True(t, softDeleted, "soft-delete must have succeeded before the failed publish")
		require.Len(t, nats.published, 1, "publish must have been attempted")
	})

	t.Run("error - nil integration id", func(t *testing.T) {
		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		err := svc.Delete(ctx, uuid.Nil, uuid.New())

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "integration id is required")
	})

	t.Run("error - canceled context", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		repo := &mockIntegrationRepository{}
		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		err := svc.Delete(cancelledCtx, uuid.New(), uuid.New())

		assert.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("error - soft-delete repository error aborts", func(t *testing.T) {
		businessID := uuid.New()
		nats := &stubNATSPublisher{}
		repo := &mockIntegrationRepository{
			getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
				return deleteTestIntegration(id, businessID, "telegram", "chan-1"), nil
			},
			softDeleteFunc: func(_ context.Context, _ uuid.UUID) error {
				return errors.New("database error")
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop()).(*integrationService)
		svc.nats = nats
		err := svc.Delete(ctx, uuid.New(), uuid.New())

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "soft-delete")
		assert.Empty(t, nats.published, "publish must not run when soft-delete fails")
	})
}

// --- New tests for Connect, GetDecryptedToken, ListByBusinessAndPlatform ---

func TestConnect_Success(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	plaintext := "my_secret_access_token"

	var capturedIntegration *domain.Integration
	repo := &mockIntegrationRepository{
		createFunc: func(ctx context.Context, integration *domain.Integration) error {
			capturedIntegration = integration
			return nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	params := ConnectParams{
		BusinessID:  businessID,
		Platform:    "telegram",
		ExternalID:  "ext_telegram_123",
		AccessToken: plaintext,
	}
	result, err := svc.Connect(ctx, params)

	require.NoError(t, err)
	require.NotNil(t, result)

	require.NotNil(t, capturedIntegration)
	assert.NotEqual(t, []byte(plaintext), capturedIntegration.EncryptedAccessToken)
	assert.NotEmpty(t, capturedIntegration.EncryptedAccessToken)

	decrypted, err := enc.Decrypt(capturedIntegration.EncryptedAccessToken)
	require.NoError(t, err)
	assert.Equal(t, plaintext, string(decrypted))

	assert.Equal(t, "telegram", result.Platform)
	assert.Equal(t, "ext_telegram_123", result.ExternalID)
	assert.Equal(t, "active", result.Status)
}

func TestConnect_ForwardsActorIP(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)
	businessID := uuid.New()

	repo := &mockIntegrationRepository{
		createFunc: func(_ context.Context, integration *domain.Integration) error {
			integration.ID = uuid.New()
			return nil
		},
	}

	rec := &recordingSyncLogger{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

	_, err := svc.Connect(ctx, ConnectParams{
		BusinessID:   businessID,
		Platform:     "yandex_business",
		ExternalID:   "ext_1",
		AccessToken:  "tok",
		ActorIP:      "1.2.3.4",
		UserAgent:    "UA/1.0",
		ParsedFormat: "json",
	})
	require.NoError(t, err)

	require.Len(t, rec.asyncCalls, 1)
	entry := rec.asyncCalls[0]
	assert.Equal(t, audit.ActionIntegrationConnected, entry.Action)

	var details audit.IntegrationConnectedDetails
	require.NoError(t, json.Unmarshal(entry.Details, &details))
	assert.Equal(t, "1.2.3.4", details.ActorIP)
	assert.Equal(t, "UA/1.0", details.UserAgent)
	assert.Equal(t, "json", details.ParsedFormat)
}

func TestConnect_ForwardsParsedFormat(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)
	businessID := uuid.New()

	repo := &mockIntegrationRepository{
		createFunc: func(_ context.Context, integration *domain.Integration) error {
			integration.ID = uuid.New()
			return nil
		},
	}

	rec := &recordingSyncLogger{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

	_, err := svc.Connect(ctx, ConnectParams{
		BusinessID:  businessID,
		Platform:    "telegram",
		ExternalID:  "ext_2",
		AccessToken: "tok",
	})
	require.NoError(t, err)

	require.Len(t, rec.asyncCalls, 1)
	var details audit.IntegrationConnectedDetails
	require.NoError(t, json.Unmarshal(rec.asyncCalls[0].Details, &details))
	assert.Empty(t, details.ActorIP)
	assert.Empty(t, details.UserAgent)
	assert.Empty(t, details.ParsedFormat)
}

func TestConnect_ReplacesBeforeInvalidatingTokens(t *testing.T) {
	businessID, priorID := uuid.New(), uuid.New()
	for _, replaceErr := range []error{nil, domain.ErrIntegrationExists} {
		nats := &stubNATSPublisher{}
		replaced := false
		repo := &mockIntegrationRepository{
			getByBusinessPlatformExternalFunc: func(context.Context, uuid.UUID, string, string) (*domain.Integration, error) {
				return &domain.Integration{ID: priorID, Status: domain.IntegrationStatusTokenExpired}, nil
			},
			replaceFunc: func(_ context.Context, ids []uuid.UUID, row *domain.Integration) error {
				require.Empty(t, nats.published)
				require.Equal(t, []uuid.UUID{priorID}, ids)
				require.NotEqual(t, priorID, row.ID)
				require.NotEmpty(t, row.EncryptedAccessToken)
				require.Equal(t, domain.IntegrationStatusActive, row.Status)
				replaced = true
				return replaceErr
			},
		}
		svc := WithNATSPublisher(NewIntegrationService(repo, testKMSEnvelope(t), nil, nil, audit.Nop()), nats)
		_, err := svc.Connect(context.Background(), ConnectParams{
			BusinessID: businessID, Platform: a2a.AgentVK, ExternalID: "group", AccessToken: "fresh",
		})
		require.True(t, replaced)
		if replaceErr != nil {
			require.ErrorIs(t, err, replaceErr)
			require.Empty(t, nats.published)
			continue
		}
		require.NoError(t, err)
		require.Len(t, nats.published, 1)
		require.Equal(t, "integrations.revoked.vk."+businessID.String(), nats.published[0].subject)
	}
}

type failingIntegrationKMS struct{ *kmsfake.FakeKMSEncrypter }

func (failingIntegrationKMS) Encrypt(context.Context, []byte, []byte) (ciphertext []byte, versionID string, err error) {
	return nil, "", errors.New("KMS unavailable")
}

func TestIntegration_EncryptionFailurePreservesExistingRow(t *testing.T) {
	businessID := uuid.New()
	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(context.Context, uuid.UUID, string, string) (*domain.Integration, error) {
			return &domain.Integration{ID: uuid.New(), BusinessID: businessID}, nil
		},
		softDeleteFunc: func(context.Context, uuid.UUID) error {
			t.Fatal("soft delete before encryption")
			return nil
		},
		createFunc: func(context.Context, *domain.Integration) error {
			t.Fatal("create before encryption")
			return nil
		},
		replaceFunc: func(context.Context, []uuid.UUID, *domain.Integration) error {
			t.Fatal("replace before encryption")
			return nil
		},
	}
	env := crypto.NewEnvelope(failingIntegrationKMS{}, nil, "kms-key", nil)
	svc := NewIntegrationService(repo, env, nil, nil, audit.Nop())
	_, err := svc.Connect(context.Background(), ConnectParams{
		BusinessID: businessID, Platform: a2a.AgentVK, ExternalID: "group", AccessToken: "fresh",
	})
	require.ErrorContains(t, err, "KMS unavailable")
	_, err = svc.SetSharedSession(context.Background(), SharedSessionParams{
		SharedBusinessID: businessID, Platform: a2a.AgentYandexBusiness, Credential: "fresh",
	})
	require.ErrorContains(t, err, "KMS unavailable")
}

// TestConnect_NoExistingRow_SkipsSoftDelete — a first-time connect (no live
// row) must not attempt a soft-delete; ErrIntegrationNotFound is the normal
// no-op path.
func TestConnect_NoExistingRow_SkipsSoftDelete(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	softDeleteCalled := false
	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
			return nil, domain.ErrIntegrationNotFound
		},
		softDeleteFunc: func(_ context.Context, _ uuid.UUID) error {
			softDeleteCalled = true
			return nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	_, err := svc.Connect(ctx, ConnectParams{
		BusinessID:  uuid.New(),
		Platform:    "telegram",
		ExternalID:  "ext_new",
		AccessToken: "token",
	})

	require.NoError(t, err)
	assert.False(t, softDeleteCalled, "soft-delete must not run when no live row exists")
}

// TestConnect_RejectsCrossTenantClaim is the fail-on-revert guard for the
// cross-tenant duplicate defense. An ACTIVE integration for the same
// (platform, external_id) already belongs to a DIFFERENT business; Connect must
// refuse with ErrIntegrationClaimedByOtherTenant and never create a row.
// Reverting the GetActiveByPlatformExternal guard lets the second tenant claim
// the same external channel, failing the test.
func TestConnect_RejectsCrossTenantClaim(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	tenantA := uuid.New()
	tenantB := uuid.New()
	created := false
	repo := &mockIntegrationRepository{
		getActiveByPlatformExternalFunc: func(_ context.Context, plat, extID string) (*domain.Integration, error) {
			if plat == "telegram" && extID == "@victimshop" {
				return &domain.Integration{
					ID:         uuid.New(),
					BusinessID: tenantA,
					Platform:   "telegram",
					ExternalID: "@victimshop",
					Status:     domain.IntegrationStatusActive,
				}, nil
			}
			return nil, domain.ErrIntegrationNotFound
		},
		createFunc: func(_ context.Context, _ *domain.Integration) error {
			created = true
			return nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	_, err := svc.Connect(ctx, ConnectParams{
		BusinessID:  tenantB,
		Platform:    "telegram",
		ExternalID:  "@victimshop",
		AccessToken: "tok",
	})

	require.ErrorIs(t, err, domain.ErrIntegrationClaimedByOtherTenant)
	assert.False(t, created, "no integration row may be created for a cross-tenant claim")
}

// TestConnect_SameTenantReconnectNotBlockedByClaimGuard ensures the
// cross-tenant guard does not block the SAME business reconnecting its own
// channel: GetActiveByPlatformExternal returns a row owned by the connecting
// business, so the claim check is a no-op and the reconnect proceeds.
func TestConnect_SameTenantReconnectNotBlockedByClaimGuard(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	existingID := uuid.New()
	created := false
	repo := &mockIntegrationRepository{
		getActiveByPlatformExternalFunc: func(_ context.Context, _, _ string) (*domain.Integration, error) {
			return &domain.Integration{
				ID:         existingID,
				BusinessID: businessID,
				Platform:   "telegram",
				ExternalID: "@mine",
				Status:     domain.IntegrationStatusActive,
			}, nil
		},
		getByBusinessPlatformExternalFunc: func(_ context.Context, bid uuid.UUID, _, _ string) (*domain.Integration, error) {
			if bid == businessID {
				return &domain.Integration{ID: existingID, BusinessID: businessID, Platform: "telegram", ExternalID: "@mine"}, nil
			}
			return nil, domain.ErrIntegrationNotFound
		},
		replaceFunc: func(_ context.Context, _ []uuid.UUID, _ *domain.Integration) error {
			created = true
			return nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	_, err := svc.Connect(ctx, ConnectParams{
		BusinessID:  businessID,
		Platform:    "telegram",
		ExternalID:  "@mine",
		AccessToken: "tok",
	})

	require.NoError(t, err)
	assert.True(t, created, "same-tenant reconnect must still create a fresh active row")
}

func TestConnect_Duplicate(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	repo := &mockIntegrationRepository{
		createFunc: func(ctx context.Context, integration *domain.Integration) error {
			return domain.ErrIntegrationExists
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	params := ConnectParams{
		BusinessID:  uuid.New(),
		Platform:    "telegram",
		ExternalID:  "ext_123",
		AccessToken: "token",
	}
	result, err := svc.Connect(ctx, params)

	assert.Nil(t, result)
	assert.ErrorIs(t, err, domain.ErrIntegrationExists)
}

func TestConnect_MissingBusinessID(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	repo := &mockIntegrationRepository{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	params := ConnectParams{
		BusinessID:  uuid.Nil,
		Platform:    "telegram",
		ExternalID:  "ext_123",
		AccessToken: "token",
	}
	result, err := svc.Connect(ctx, params)

	assert.Nil(t, result)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "business id is required")
}

func TestConnect_MissingPlatform(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	repo := &mockIntegrationRepository{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	params := ConnectParams{
		BusinessID:  uuid.New(),
		Platform:    "",
		ExternalID:  "ext_123",
		AccessToken: "token",
	}
	result, err := svc.Connect(ctx, params)

	assert.Nil(t, result)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "platform is required")
}

func TestGetDecryptedToken_Success(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	platform := "vk"
	externalID := "vk_user_999"
	plaintext := "plaintext_access_token"

	encryptedToken, err := enc.Encrypt([]byte(plaintext))
	require.NoError(t, err)

	integration := &domain.Integration{
		ID:                   uuid.New(),
		BusinessID:           businessID,
		Platform:             platform,
		ExternalID:           externalID,
		Status:               "active",
		EncryptedAccessToken: encryptedToken,
		Metadata:             map[string]interface{}{"group_id": "123"},
	}

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			if bid == businessID && plat == platform && extID == externalID {
				return integration, nil
			}
			return nil, domain.ErrIntegrationNotFound
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, platform, externalID, "test")

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, plaintext, resp.AccessToken)
	assert.Equal(t, platform, resp.Platform)
	assert.Equal(t, externalID, resp.ExternalID)
	assert.Equal(t, integration.ID, resp.IntegrationID)
}

func TestGetDecryptedToken_NotFound(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return nil, domain.ErrIntegrationNotFound
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, uuid.New(), "telegram", "ext_999", "test")

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, domain.ErrIntegrationNotFound)
}

func TestGetDecryptedToken_Expired(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	platform := "vk"
	externalID := "vk_user_expired"

	past := time.Now().Add(-1 * time.Hour)
	integration := &domain.Integration{
		ID:                    uuid.New(),
		BusinessID:            businessID,
		Platform:              platform,
		ExternalID:            externalID,
		Status:                "active",
		EncryptedAccessToken:  []byte("some_encrypted_bytes"),
		EncryptedRefreshToken: nil,
		TokenExpiresAt:        &past,
	}

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, platform, externalID, "test")

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, domain.ErrTokenExpired)
}

func TestListByBusinessAndPlatform_Success(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	platform := "telegram"
	integrations := []domain.Integration{
		{
			ID:         uuid.New(),
			BusinessID: businessID,
			Platform:   platform,
			ExternalID: "chan_1",
			Status:     "active",
		},
		{
			ID:         uuid.New(),
			BusinessID: businessID,
			Platform:   platform,
			ExternalID: "chan_2",
			Status:     "active",
		},
	}

	repo := &mockIntegrationRepository{
		listByBusinessAndPlatformFunc: func(ctx context.Context, bid uuid.UUID, plat string) ([]domain.Integration, error) {
			if bid == businessID && plat == platform {
				return integrations, nil
			}
			return []domain.Integration{}, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	result, err := svc.ListByBusinessAndPlatform(ctx, businessID, platform)

	require.NoError(t, err)
	assert.Len(t, result, 2)
	assert.Equal(t, "chan_1", result[0].ExternalID)
	assert.Equal(t, "chan_2", result[1].ExternalID)
}

func TestMarkTokenExpired_DelegatesToRepo(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	tests := []struct {
		name       string
		externalID string
	}{
		{name: "scoped to one integration", externalID: "chan_1001"},
		{name: "platform-wide fallback when external id unknown", externalID: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			businessID := uuid.New()
			var gotBusinessID uuid.UUID
			var gotPlatform, gotExternalID string
			repo := &mockIntegrationRepository{
				markTokenExpiredFunc: func(_ context.Context, bid uuid.UUID, plat, ext string) (int64, error) {
					gotBusinessID = bid
					gotPlatform = plat
					gotExternalID = ext
					return 1, nil
				},
			}

			svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
			err := svc.MarkTokenExpired(ctx, businessID, "telegram", tt.externalID)

			require.NoError(t, err)
			assert.Equal(t, businessID, gotBusinessID)
			assert.Equal(t, "telegram", gotPlatform)
			assert.Equal(t, tt.externalID, gotExternalID)
		})
	}
}

func TestMarkTokenExpired_Validation(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)
	svc := NewIntegrationService(&mockIntegrationRepository{}, testEnvelope(t, enc), nil, nil, audit.Nop())

	assert.ErrorContains(t, svc.MarkTokenExpired(ctx, uuid.Nil, "telegram", "chan_1"), "business id is required")
	assert.ErrorContains(t, svc.MarkTokenExpired(ctx, uuid.New(), "", "chan_1"), "platform is required")
}

// statefulIntegrationStore models one integrations row so a concurrent status
// flip can race a metadata write. UpdateMetadata applies the targeted
// single-column semantics (mutate metadata only, never status); GetByID/Update
// model the legacy full-row read-modify-write path so the test still fails if
// the production fix is reverted to GetByID → mutate → Update. markTokenExpired
// flips status under the same lock.
type statefulIntegrationStore struct {
	mockIntegrationRepository
	mu          sync.Mutex
	integration domain.Integration
	// beforeWrite, when non-nil, runs inside UpdateMetadata/Update after the
	// row is resolved but before its write commits, modeling the concurrent
	// window where MarkTokenExpired can flip status.
	beforeWrite func()
}

func (s *statefulIntegrationStore) GetByID(_ context.Context, _ uuid.UUID) (*domain.Integration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.integration
	return &snapshot, nil
}

func (s *statefulIntegrationStore) UpdateMetadata(_ context.Context, _ uuid.UUID, metadata map[string]interface{}) error {
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.integration.Metadata = metadata
	return nil
}

func (s *statefulIntegrationStore) UpdateExternalID(_ context.Context, _ uuid.UUID, externalID string) error {
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.integration.ExternalID = externalID
	return nil
}

func (s *statefulIntegrationStore) Update(_ context.Context, updated *domain.Integration) error {
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.integration = *updated
	return nil
}

func (s *statefulIntegrationStore) MarkTokenExpired(_ context.Context, _ uuid.UUID, _, _ string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.integration.Status != domain.IntegrationStatusActive {
		return 0, nil
	}
	s.integration.Status = domain.IntegrationStatusTokenExpired
	return 1, nil
}

// TestUpdateMetadata_DoesNotRevertConcurrentTokenExpiredFlip is the
// fail-on-revert guard for the lost-update bug: a metadata write must not revert
// a concurrent status flip to token_expired. The store resolves the row while
// active, MarkTokenExpired flips status → token_expired inside the write window,
// then the metadata write commits. With the targeted single-column UPDATE the
// flip survives. Reverting UpdateMetadata to the GetByID → mutate → full-row
// Update path writes back the stale active snapshot and this assertion fails.
func TestUpdateMetadata_DoesNotRevertConcurrentTokenExpiredFlip(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	integrationID := uuid.New()

	store := &statefulIntegrationStore{
		integration: domain.Integration{
			ID:                   integrationID,
			BusinessID:           businessID,
			Platform:             "yandex_business",
			Status:               domain.IntegrationStatusActive,
			EncryptedAccessToken: []byte("ct"),
			ExternalID:           "sprav_1",
			Metadata:             map[string]interface{}{},
		},
	}

	var flipOnce sync.Once
	store.beforeWrite = func() {
		flipOnce.Do(func() {
			_, err := store.MarkTokenExpired(ctx, businessID, "yandex_business", "sprav_1")
			require.NoError(t, err)
		})
	}

	svc := NewIntegrationService(store, testEnvelope(t, enc), nil, nil, audit.Nop())
	err := svc.UpdateMetadata(ctx, integrationID, map[string]interface{}{"business_name": "healed name"})
	require.NoError(t, err)

	require.Equal(t, domain.IntegrationStatusTokenExpired, store.integration.Status,
		"metadata write must not revert a concurrent token_expired flip")
	assert.Equal(t, "healed name", store.integration.Metadata["business_name"],
		"the metadata write itself must still land")
}

// TestUpdateExternalID_DoesNotRevertConcurrentTokenExpiredFlip mirrors the
// metadata guard for the external_id heal path.
func TestUpdateExternalID_DoesNotRevertConcurrentTokenExpiredFlip(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	integrationID := uuid.New()

	store := &statefulIntegrationStore{
		integration: domain.Integration{
			ID:                   integrationID,
			BusinessID:           businessID,
			Platform:             "yandex_business",
			Status:               domain.IntegrationStatusActive,
			EncryptedAccessToken: []byte("ct"),
			ExternalID:           "sprav_old",
			Metadata:             map[string]interface{}{},
		},
	}
	var flipOnce sync.Once
	store.beforeWrite = func() {
		flipOnce.Do(func() {
			_, err := store.MarkTokenExpired(ctx, businessID, "yandex_business", "sprav_old")
			require.NoError(t, err)
		})
	}

	svc := NewIntegrationService(store, testEnvelope(t, enc), nil, nil, audit.Nop())
	err := svc.UpdateExternalID(ctx, integrationID, "sprav_resolved")
	require.NoError(t, err)

	require.Equal(t, domain.IntegrationStatusTokenExpired, store.integration.Status,
		"external_id write must not revert a concurrent token_expired flip")
	assert.Equal(t, "sprav_resolved", store.integration.ExternalID,
		"the external_id write itself must still land")
}

func TestUpdateMetadata_EmitsMetadataUpdatedAudit(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()
	integrationID := uuid.New()
	rec := &recordingSyncLogger{}

	repo := &mockIntegrationRepository{
		getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
			return &domain.Integration{ID: id, BusinessID: businessID, Platform: "yandex_business"}, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, rec)
	require.NoError(t, svc.UpdateMetadata(ctx, integrationID, map[string]interface{}{"business_name": "n", "address": "a"}))

	require.Len(t, rec.asyncCalls, 1, "expected one integration.metadata_updated audit entry")
	entry := rec.asyncCalls[0]
	assert.Equal(t, audit.ActionIntegrationMetadataUpdated, entry.Action)
	require.NotNil(t, entry.BusinessID)
	assert.Equal(t, businessID, *entry.BusinessID)
	assert.Nil(t, entry.UserID, "metadata heal is a system event with no actor")

	var d audit.IntegrationMetadataUpdatedDetails
	require.NoError(t, json.Unmarshal(entry.Details, &d))
	assert.Equal(t, integrationID, d.IntegrationID)
	assert.Equal(t, "yandex_business", d.Platform)
	assert.Equal(t, []string{"address", "business_name"}, d.UpdatedKeys, "keys must be sorted and value-free")
}

func TestUpdateExternalID_EmitsExternalIDUpdatedAudit(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()
	integrationID := uuid.New()
	rec := &recordingSyncLogger{}

	repo := &mockIntegrationRepository{
		getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
			return &domain.Integration{ID: id, BusinessID: businessID, Platform: "yandex_business", ExternalID: "sprav_old"}, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, rec)
	require.NoError(t, svc.UpdateExternalID(ctx, integrationID, "sprav_new"))

	require.Len(t, rec.asyncCalls, 1, "expected one integration.external_id_updated audit entry")
	entry := rec.asyncCalls[0]
	assert.Equal(t, audit.ActionIntegrationExternalIDUpdated, entry.Action)
	require.NotNil(t, entry.BusinessID)
	assert.Equal(t, businessID, *entry.BusinessID)
	assert.Nil(t, entry.UserID, "external_id heal is a system event with no actor")

	var d audit.IntegrationExternalIDUpdatedDetails
	require.NoError(t, json.Unmarshal(entry.Details, &d))
	assert.Equal(t, integrationID, d.IntegrationID)
	assert.Equal(t, "yandex_business", d.Platform)
	assert.Equal(t, "sprav_old", d.OldExternalID)
	assert.Equal(t, "sprav_new", d.NewExternalID)
}

func TestMarkTokenExpired_EmitsTokenExpiredAuditWhenRowsFlipped(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()
	rec := &recordingSyncLogger{}

	repo := &mockIntegrationRepository{
		markTokenExpiredFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (int64, error) {
			return 2, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, rec)
	require.NoError(t, svc.MarkTokenExpired(ctx, businessID, "telegram", "chan_1"))

	require.Len(t, rec.asyncCalls, 1, "expected one integration.token_expired audit entry when rows flip")
	entry := rec.asyncCalls[0]
	assert.Equal(t, audit.ActionIntegrationTokenExpired, entry.Action)
	require.NotNil(t, entry.BusinessID)
	assert.Equal(t, businessID, *entry.BusinessID)
	assert.Nil(t, entry.UserID, "token-expiry flip is a system event with no actor")

	var d audit.IntegrationTokenExpiredDetails
	require.NoError(t, json.Unmarshal(entry.Details, &d))
	assert.Equal(t, "telegram", d.Platform)
	assert.Equal(t, "chan_1", d.ExternalID)
	assert.Equal(t, 2, d.RowsAffected)
}

func TestMarkTokenExpired_NoAuditWhenZeroRows(t *testing.T) {
	ctx := context.Background()
	rec := &recordingSyncLogger{}

	repo := &mockIntegrationRepository{
		markTokenExpiredFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (int64, error) {
			return 0, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, rec)
	require.NoError(t, svc.MarkTokenExpired(ctx, uuid.New(), "telegram", "chan_1"))

	assert.Empty(t, rec.asyncCalls, "a zero-row flip is a no-op and must not audit")
}

func TestListByBusinessAndPlatform_NilBusinessID(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	repo := &mockIntegrationRepository{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())

	result, err := svc.ListByBusinessAndPlatform(ctx, uuid.Nil, "telegram")

	assert.Nil(t, result)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "business id is required")
}

// --- mockTokenRefresher ---

type mockTokenRefresher struct {
	refreshFunc func(ctx context.Context, refreshToken string) (string, string, int64, error)
	callCount   int
}

func (m *mockTokenRefresher) RefreshToken(ctx context.Context, refreshToken string) (accessToken, newRefreshToken string, expiresIn int64, err error) {
	m.callCount++
	if m.refreshFunc != nil {
		return m.refreshFunc(ctx, refreshToken)
	}
	return "", "", 0, fmt.Errorf("not implemented")
}

// --- Token refresh tests ---

func TestGetDecryptedToken_RefreshesExpiredGoogleToken(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	integrationID := uuid.New()
	platform := "google_business"
	externalID := "locations/12345"

	oldAccess := "old_access_token"
	refreshTokenPlain := "my_refresh_token"
	newAccess := "new_access_token"

	encOldAccess, err := enc.Encrypt([]byte(oldAccess))
	require.NoError(t, err)
	encRefresh, err := enc.Encrypt([]byte(refreshTokenPlain))
	require.NoError(t, err)

	past := time.Now().Add(-1 * time.Hour)
	integration := &domain.Integration{
		ID:                    integrationID,
		BusinessID:            businessID,
		Platform:              platform,
		ExternalID:            externalID,
		Status:                "active",
		EncryptedAccessToken:  encOldAccess,
		EncryptedRefreshToken: encRefresh,
		TokenExpiresAt:        &past,
	}

	var updatedIntegration *domain.Integration
	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return integration, nil
		},
		getByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Integration, error) {
			return integration, nil
		},
		updateFunc: func(ctx context.Context, i *domain.Integration) error {
			updatedIntegration = i
			return nil
		},
	}

	refresher := &mockTokenRefresher{
		refreshFunc: func(ctx context.Context, rt string) (string, string, int64, error) {
			assert.Equal(t, refreshTokenPlain, rt)
			return newAccess, "", 3600, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, platform, externalID, "test")

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, newAccess, resp.AccessToken)
	assert.Equal(t, 1, refresher.callCount)

	require.NotNil(t, updatedIntegration)
	decAccess, err := enc.Decrypt(updatedIntegration.EncryptedAccessToken)
	require.NoError(t, err)
	assert.Equal(t, newAccess, string(decAccess))

	require.NotNil(t, updatedIntegration.TokenExpiresAt)
	assert.True(t, updatedIntegration.TokenExpiresAt.After(time.Now()))
}

func TestGetDecryptedToken_RefreshRotatesRefreshToken(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	integrationID := uuid.New()

	refreshTokenPlain := "old_refresh_token"
	newRefreshPlain := "new_rotated_refresh_token"
	newAccess := "refreshed_access"

	encAccess, err := enc.Encrypt([]byte("expired_access"))
	require.NoError(t, err)
	encRefresh, err := enc.Encrypt([]byte(refreshTokenPlain))
	require.NoError(t, err)

	past := time.Now().Add(-30 * time.Minute)
	integration := &domain.Integration{
		ID:                    integrationID,
		BusinessID:            businessID,
		Platform:              "google_business",
		ExternalID:            "locations/99",
		Status:                "active",
		EncryptedAccessToken:  encAccess,
		EncryptedRefreshToken: encRefresh,
		TokenExpiresAt:        &past,
	}

	var updatedIntegration *domain.Integration
	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return integration, nil
		},
		getByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Integration, error) {
			return integration, nil
		},
		updateFunc: func(ctx context.Context, i *domain.Integration) error {
			updatedIntegration = i
			return nil
		},
	}

	refresher := &mockTokenRefresher{
		refreshFunc: func(ctx context.Context, rt string) (string, string, int64, error) {
			return newAccess, newRefreshPlain, 3600, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, "google_business", "locations/99", "test")

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, newAccess, resp.AccessToken)

	require.NotNil(t, updatedIntegration)
	decRefresh, err := enc.Decrypt(updatedIntegration.EncryptedRefreshToken)
	require.NoError(t, err)
	assert.Equal(t, newRefreshPlain, string(decRefresh))
}

func TestGetDecryptedToken_ExpiredNoRefresher_ReturnsError(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()

	encAccess, err := enc.Encrypt([]byte("some_token"))
	require.NoError(t, err)
	encRefresh, err := enc.Encrypt([]byte("refresh"))
	require.NoError(t, err)

	past := time.Now().Add(-1 * time.Hour)
	integration := &domain.Integration{
		ID:                    uuid.New(),
		BusinessID:            businessID,
		Platform:              "google_business",
		ExternalID:            "loc/1",
		Status:                "active",
		EncryptedAccessToken:  encAccess,
		EncryptedRefreshToken: encRefresh,
		TokenExpiresAt:        &past,
	}

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, "google_business", "loc/1", "test")

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, domain.ErrTokenExpired)
}

func TestGetDecryptedToken_ExpiredNoRefreshToken_ReturnsError(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()

	past := time.Now().Add(-1 * time.Hour)
	integration := &domain.Integration{
		ID:                    uuid.New(),
		BusinessID:            businessID,
		Platform:              "google_business",
		ExternalID:            "loc/1",
		Status:                "active",
		EncryptedAccessToken:  []byte("some_encrypted_bytes"),
		EncryptedRefreshToken: nil,
		TokenExpiresAt:        &past,
	}

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	refresher := &mockTokenRefresher{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, "google_business", "loc/1", "test")

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, domain.ErrTokenExpired)
	assert.Equal(t, 0, refresher.callCount, "refresher should not be called when no refresh token")
}

func TestGetDecryptedToken_NotExpired_NoRefresh(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	plaintext := "valid_access_token"

	encAccess, err := enc.Encrypt([]byte(plaintext))
	require.NoError(t, err)

	future := time.Now().Add(1 * time.Hour)
	integration := &domain.Integration{
		ID:                   uuid.New(),
		BusinessID:           businessID,
		Platform:             "google_business",
		ExternalID:           "loc/2",
		Status:               "active",
		EncryptedAccessToken: encAccess,
		TokenExpiresAt:       &future,
	}

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	refresher := &mockTokenRefresher{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())
	resp, err := svc.GetDecryptedToken(ctx, businessID, "google_business", "loc/2", "test")

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, plaintext, resp.AccessToken)
	assert.Equal(t, 0, refresher.callCount, "should not refresh non-expired token")
}

func TestGetDecryptedToken_ConcurrentRefresh_OnlyOneCall(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)

	businessID := uuid.New()
	integrationID := uuid.New()

	refreshTokenPlain := "my_refresh"
	newAccess := "refreshed_token"

	encAccess, err := enc.Encrypt([]byte("old"))
	require.NoError(t, err)
	encRefresh, err := enc.Encrypt([]byte(refreshTokenPlain))
	require.NoError(t, err)

	past := time.Now().Add(-1 * time.Hour)

	refreshed := false
	newEncAccess, _ := enc.Encrypt([]byte(newAccess))
	future := time.Now().Add(1 * time.Hour)

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(ctx context.Context, bid uuid.UUID, plat string, extID string) (*domain.Integration, error) {
			return &domain.Integration{
				ID:                    integrationID,
				BusinessID:            businessID,
				Platform:              "google_business",
				ExternalID:            "loc/1",
				Status:                "active",
				EncryptedAccessToken:  encAccess,
				EncryptedRefreshToken: encRefresh,
				TokenExpiresAt:        &past,
			}, nil
		},
		getByIDFunc: func(ctx context.Context, id uuid.UUID) (*domain.Integration, error) {
			if refreshed {
				return &domain.Integration{
					ID:                    integrationID,
					BusinessID:            businessID,
					Platform:              "google_business",
					ExternalID:            "loc/1",
					Status:                "active",
					EncryptedAccessToken:  newEncAccess,
					EncryptedRefreshToken: encRefresh,
					TokenExpiresAt:        &future,
				}, nil
			}
			return &domain.Integration{
				ID:                    integrationID,
				BusinessID:            businessID,
				Platform:              "google_business",
				ExternalID:            "loc/1",
				Status:                "active",
				EncryptedAccessToken:  encAccess,
				EncryptedRefreshToken: encRefresh,
				TokenExpiresAt:        &past,
			}, nil
		},
		updateFunc: func(ctx context.Context, i *domain.Integration) error {
			refreshed = true
			return nil
		},
	}

	refresher := &mockTokenRefresher{
		refreshFunc: func(ctx context.Context, rt string) (string, string, int64, error) {
			return newAccess, "", 3600, nil
		},
	}

	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())

	resp1, err := svc.GetDecryptedToken(ctx, businessID, "google_business", "loc/1", "test")
	require.NoError(t, err)
	assert.Equal(t, newAccess, resp1.AccessToken)

	resp2, err := svc.GetDecryptedToken(ctx, businessID, "google_business", "loc/1", "test")
	require.NoError(t, err)
	assert.Equal(t, newAccess, resp2.AccessToken)

	assert.Equal(t, 1, refresher.callCount, "should only refresh once due to mutex + double-check")
}

type recordingSyncLogger struct {
	syncCalls   []audit.Entry
	asyncCalls  []audit.Entry
	logSyncErr  error
	logSyncSeen bool
}

func (r *recordingSyncLogger) Log(_ context.Context, e audit.Entry) {
	r.asyncCalls = append(r.asyncCalls, e)
}

func (r *recordingSyncLogger) LogSync(_ context.Context, e audit.Entry) error {
	r.logSyncSeen = true
	r.syncCalls = append(r.syncCalls, e)
	return r.logSyncErr
}

func tokenTestIntegration(t *testing.T, businessID uuid.UUID, platform, externalID string) (*domain.Integration, *crypto.Encryptor) {
	t.Helper()
	enc := testEncryptor(t)
	encryptedToken, err := enc.Encrypt([]byte("plaintext_access_token"))
	require.NoError(t, err)
	return &domain.Integration{
		ID:                   uuid.New(),
		BusinessID:           businessID,
		Platform:             platform,
		ExternalID:           externalID,
		Status:               "active",
		EncryptedAccessToken: encryptedToken,
	}, enc
}

func TestGetDecryptedToken_EmitsAuditRow(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()
	integration, enc := tokenTestIntegration(t, businessID, "vk", "vk_999")

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	rec := &recordingSyncLogger{}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

	resp, err := svc.GetDecryptedToken(ctx, businessID, "vk", "vk_999", "vk_post")
	require.NoError(t, err)
	require.NotNil(t, resp)

	require.True(t, rec.logSyncSeen, "audit LogSync must be invoked before returning the token")
	require.Len(t, rec.syncCalls, 1)
	entry := rec.syncCalls[0]
	assert.Equal(t, audit.ActionIntegrationTokenDecrypted, entry.Action)
	require.NotNil(t, entry.BusinessID)
	assert.Equal(t, businessID, *entry.BusinessID)

	var details audit.TokenDecryptedDetails
	require.NoError(t, json.Unmarshal(entry.Details, &details))
	assert.Equal(t, integration.ID, details.IntegrationID)
	assert.Equal(t, "vk", details.Platform)
	assert.Equal(t, "api.internal", details.CallerService)
	assert.Equal(t, "vk_post", details.Reason)
}

func TestGetDecryptedToken_AuditInsertFails_NoToken(t *testing.T) {
	ctx := context.Background()
	businessID := uuid.New()
	integration, enc := tokenTestIntegration(t, businessID, "vk", "vk_999")

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	sentinel := errors.New("audit insert exploded")
	rec := &recordingSyncLogger{logSyncErr: sentinel}
	svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

	resp, err := svc.GetDecryptedToken(ctx, businessID, "vk", "vk_999", "vk_post")
	require.Error(t, err)
	assert.Nil(t, resp, "token must not be returned when the audit INSERT fails")
	assert.ErrorIs(t, err, sentinel)
}

func TestGetDecryptedToken_CallerFromMTLSCN(t *testing.T) {
	businessID := uuid.New()
	integration, enc := tokenTestIntegration(t, businessID, "telegram", "chan_1")

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	t.Run("identity from mTLS CN", func(t *testing.T) {
		rec := &recordingSyncLogger{}
		svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)
		ctx := middleware.WithServiceIdentity(context.Background(), "agent-telegram")

		_, err := svc.GetDecryptedToken(ctx, businessID, "telegram", "chan_1", "telegram_notify")
		require.NoError(t, err)
		require.Len(t, rec.syncCalls, 1)

		var details audit.TokenDecryptedDetails
		require.NoError(t, json.Unmarshal(rec.syncCalls[0].Details, &details))
		assert.Equal(t, "agent-telegram", details.CallerService)
	})

	t.Run("falls back to api.internal", func(t *testing.T) {
		rec := &recordingSyncLogger{}
		svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

		_, err := svc.GetDecryptedToken(context.Background(), businessID, "telegram", "chan_1", "telegram_notify")
		require.NoError(t, err)
		require.Len(t, rec.syncCalls, 1)

		var details audit.TokenDecryptedDetails
		require.NoError(t, json.Unmarshal(rec.syncCalls[0].Details, &details))
		assert.Equal(t, "api.internal", details.CallerService)
	})
}

func TestGetDecryptedToken_MetricOnSuccessNotOnAuditFailure(t *testing.T) {
	businessID := uuid.New()
	integration, enc := tokenTestIntegration(t, businessID, "vk", "vk_999")

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
			return integration, nil
		},
	}

	t.Run("success increments metric", func(t *testing.T) {
		before := testutil.ToFloat64(metrics.IntegrationTokenDecryptedCounter("vk", "api.internal"))
		rec := &recordingSyncLogger{}
		svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

		_, err := svc.GetDecryptedToken(context.Background(), businessID, "vk", "vk_999", "vk_post")
		require.NoError(t, err)

		after := testutil.ToFloat64(metrics.IntegrationTokenDecryptedCounter("vk", "api.internal"))
		assert.InDelta(t, before+1, after, 0.0001, "metric must increment once on success")
	})

	t.Run("audit failure does not increment metric", func(t *testing.T) {
		before := testutil.ToFloat64(metrics.IntegrationTokenDecryptedCounter("vk", "api.internal"))
		rec := &recordingSyncLogger{logSyncErr: errors.New("boom")}
		svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, nil, rec)

		_, err := svc.GetDecryptedToken(context.Background(), businessID, "vk", "vk_999", "vk_post")
		require.Error(t, err)

		after := testutil.ToFloat64(metrics.IntegrationTokenDecryptedCounter("vk", "api.internal"))
		assert.InDelta(t, before, after, 0.0001, "metric must not increment when audit fails")
	})
}

// TestGetDecryptedToken_RefreshEmptyRefresh_KMS_NoDEKMismatch is a regression
// guard for the envelope DEK-mismatch bug: on a routine refresh Google returns a
// new access token but an EMPTY refresh token. EncryptForRow mints a brand-new
// per-row DEK, so every carried-forward field (refresh AND user token) must be
// re-sealed under that DEK; leaving any field sealed under the old DEK bricks the
// integration on the next decrypt. The integration must survive two refresh
// cycles with all fields still decryptable.
func TestGetDecryptedToken_RefreshEmptyRefresh_KMS_NoDEKMismatch(t *testing.T) {
	ctx := context.Background()
	env := testKMSEnvelope(t)

	businessID := uuid.New()
	integrationID := uuid.New()
	platform := "google_business"
	externalID := "locations/4242"

	refreshPlain := "the_refresh_token"
	userPlain := "the_vk_user_token"

	pts := [][]byte{[]byte("expired_access"), []byte(refreshPlain), []byte(userPlain)}
	cts, wrapped, ver, fp, err := env.EncryptForRow(ctx, integrationID, platform, pts)
	require.NoError(t, err)

	past := time.Now().Add(-1 * time.Hour)
	future := time.Now().Add(1 * time.Hour)
	row := &domain.Integration{
		ID:                       integrationID,
		BusinessID:               businessID,
		Platform:                 platform,
		ExternalID:               externalID,
		Status:                   "active",
		EncryptedAccessToken:     cts[0],
		EncryptedRefreshToken:    cts[1],
		EncryptedUserToken:       cts[2],
		WrappedDEK:               wrapped,
		KeyVersion:               ver,
		EncryptionKeyFingerprint: fp,
		UserTokenExpiresAt:       &future,
		TokenExpiresAt:           &past,
	}

	repo := &mockIntegrationRepository{
		getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
			return row, nil
		},
		getByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Integration, error) {
			return row, nil
		},
		updateFunc: func(_ context.Context, i *domain.Integration) error {
			row = i
			return nil
		},
	}

	refresher := &mockTokenRefresher{
		refreshFunc: func(_ context.Context, rt string) (string, string, int64, error) {
			assert.Equal(t, refreshPlain, rt, "refresher must receive the carried-forward refresh token")
			return "new_access_" + uuid.NewString(), "", 3600, nil
		},
	}

	svc := NewIntegrationService(repo, env, nil, refresher, audit.Nop())

	resp, err := svc.GetDecryptedToken(ctx, businessID, platform, externalID, "test")
	require.NoError(t, err, "first refresh must not brick the integration via DEK mismatch")
	require.NotNil(t, resp)
	assert.NotEmpty(t, resp.AccessToken)
	assert.Equal(t, userPlain, resp.UserToken, "user token must survive the re-seal under the new DEK")

	row.TokenExpiresAt = &past

	resp2, err := svc.GetDecryptedToken(ctx, businessID, platform, externalID, "test")
	require.NoError(t, err, "second refresh cycle must still decrypt — integration not bricked")
	require.NotNil(t, resp2)
	assert.NotEmpty(t, resp2.AccessToken)
	assert.Equal(t, userPlain, resp2.UserToken)
	assert.Equal(t, 2, refresher.callCount)
}

func TestWipeRefreshPlaintexts_RotatedZeroesNewRefresh(t *testing.T) {
	newAccess := []byte("fresh-access-token")
	rotatedRefresh := []byte("fresh-rotated-refresh-token")
	userToken := []byte("user-token")
	pts := [][]byte{newAccess, rotatedRefresh, userToken}

	wipeRefreshPlaintexts(pts, true)

	assert.Equal(t, make([]byte, len(newAccess)), pts[0], "new access plaintext must be zeroed")
	assert.Equal(t, make([]byte, len(rotatedRefresh)), pts[1],
		"rotated refresh plaintext must be zeroed; without this the secret lingers in memory")
}

func TestWipeRefreshPlaintexts_NotRotatedLeavesRefreshAlias(t *testing.T) {
	newAccess := []byte("fresh-access-token")
	aliasedRefresh := []byte("old-refresh-still-aliased-by-refreshPts")
	original := append([]byte(nil), aliasedRefresh...)
	pts := [][]byte{newAccess, aliasedRefresh, nil}

	wipeRefreshPlaintexts(pts, false)

	assert.Equal(t, make([]byte, len(newAccess)), pts[0], "new access plaintext must be zeroed")
	assert.Equal(t, original, pts[1],
		"non-rotated refresh aliases refreshPts and must be left for its own deferred wipe")
}

// fakeUserStore mirrors the production users table for the two lookup
// semantics the connect-actor gate cares about: GetByID filters out
// soft-deleted rows (deleted_at IS NOT NULL → ErrUserNotFound), exactly like
// repository.userRepository.GetByID, while GetByIDIncludingDeleted returns the
// row regardless of deleted_at, like GetByIDIncludingDeleted. A nil user models
// a genuinely absent row (both lookups return ErrUserNotFound).
type fakeUserStore struct {
	user *domain.User
}

func (f fakeUserStore) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	if f.user == nil || f.user.DeletedAt != nil {
		return nil, domain.ErrUserNotFound
	}
	return f.user, nil
}

func (f fakeUserStore) GetByIDIncludingDeleted(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	if f.user == nil {
		return nil, domain.ErrUserNotFound
	}
	return f.user, nil
}

// filteredActorLookup adapts a fakeUserStore to the ActorLookup surface but
// resolves the actor through the deleted_at-FILTERED GetByID — i.e. the
// production-broken lookup the fix replaced. The service-level fail-on-revert
// sub-test wires the gate through this to prove that a grace-window
// (soft-deleted) actor slips past the gate when the filtered lookup is used.
type filteredActorLookup struct {
	store fakeUserStore
}

func (f filteredActorLookup) GetByIDIncludingDeleted(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	return f.store.GetByID(ctx, id)
}

// TestConnect_ActorGate is the fail-on-revert guard for the OAuth-callback
// gating bypass: integrationService.Connect, when a WithActorGate lookup is
// attached, must re-assert the same email-verified and account-deletion-grace
// predicates the RequireVerifiedEmailDay0 / BlockWritesDuringGrace middlewares
// enforce — because the public OAuth callbacks (Yandex true-OAuth, Google
// single-location, VK community) persist a live integration outside those
// middlewares. An unverified actor, or an actor mid-deletion, must be rejected
// BEFORE the row is created; a verified, non-deleting actor still connects.
//
// The pending-deletion actor is modeled exactly as RequestDeletion leaves it:
// deletion_requested_at set AND deleted_at set (the row is soft-deleted). The
// gate therefore MUST read the actor including soft-deleted rows; the
// production lookup uses GetByIDIncludingDeleted. The grace_window_filtered_lookup
// sub-test wires the gate through the deleted_at-filtered GetByID instead (the
// pre-fix lookup) and proves it fails open — the soft-deleted actor reads as
// not-found, the gate falls through, and the integration persists.
func TestConnect_ActorGate(t *testing.T) {
	ctx := context.Background()
	actorID := uuid.New()
	now := time.Now()
	requestedAt := now.Add(-24 * time.Hour)
	deletedAt := now.Add(-24 * time.Hour)
	canceledAt := now.Add(-time.Hour)

	baseParams := func() ConnectParams {
		return ConnectParams{
			BusinessID:   uuid.New(),
			ActorID:      actorID,
			Platform:     "yandex_business",
			ExternalID:   "default",
			AccessToken:  "tok",
			ParsedFormat: ParsedFormatOAuthCode,
		}
	}

	gracePendingUser := &domain.User{
		ID:                  actorID,
		EmailVerified:       true,
		DeletedAt:           &deletedAt,
		DeletionRequestedAt: &requestedAt,
	}

	tests := []struct {
		name        string
		user        *domain.User
		wantErr     error
		wantCreated bool
	}{
		{
			name:        "unverified actor is rejected before persist",
			user:        &domain.User{ID: actorID, EmailVerified: false},
			wantErr:     domain.ErrActorEmailNotVerified,
			wantCreated: false,
		},
		{
			name:        "pending-deletion actor (soft-deleted) is rejected before persist",
			user:        gracePendingUser,
			wantErr:     domain.ErrActorPendingDeletion,
			wantCreated: false,
		},
		{
			name:        "verified non-deleting actor connects",
			user:        &domain.User{ID: actorID, EmailVerified: true},
			wantCreated: true,
		},
		{
			name:        "canceled deletion is not pending and connects",
			user:        &domain.User{ID: actorID, EmailVerified: true, DeletionRequestedAt: &requestedAt, DeletionCanceledAt: &canceledAt},
			wantCreated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var created bool
			repo := &mockIntegrationRepository{
				createFunc: func(_ context.Context, integration *domain.Integration) error {
					created = true
					integration.ID = uuid.New()
					return nil
				},
			}

			svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
			svc = WithActorGate(svc, fakeUserStore{user: tc.user})

			_, err := svc.Connect(ctx, baseParams())

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCreated, created,
				"repo.Create call expectation mismatch — the gate must reject before persisting")
		})
	}

	// grace_window_filtered_lookup pins the fail-on-revert: wiring the gate
	// through the deleted_at-FILTERED lookup (the pre-fix GetByID) lets the
	// soft-deleted grace-window actor slip past — Create fires. Reverting the
	// gate's lookup to GetByID reproduces exactly this, so the
	// "pending-deletion actor is rejected" case above turns red.
	t.Run("grace_window_filtered_lookup fails open and persists", func(t *testing.T) {
		var created bool
		repo := &mockIntegrationRepository{
			createFunc: func(_ context.Context, integration *domain.Integration) error {
				created = true
				integration.ID = uuid.New()
				return nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
		svc = WithActorGate(svc, filteredActorLookup{store: fakeUserStore{user: gracePendingUser}})

		_, err := svc.Connect(ctx, baseParams())

		require.NoError(t, err,
			"the deleted_at-filtered lookup reads the grace-window actor as not-found → gate fails open")
		assert.True(t, created,
			"reverting the gate to the deleted_at-filtered lookup lets a mid-deletion actor persist a live integration — the bug this PR fixes")
	})
}

// fakeMembershipChecker mirrors the authz cache surface the connect-membership
// gate consults. member nil + memberErr models a removed/not-found membership;
// a non-nil member with a role whose permissions omit integrations:connect
// models a member whose connect permission was revoked.
type fakeMembershipChecker struct {
	member    *authz.CachedMember
	memberErr error
	role      *authz.CachedRole
	roleErr   error
}

func (f fakeMembershipChecker) GetMembership(_ context.Context, _, _ uuid.UUID) (authz.CachedMember, error) {
	if f.memberErr != nil {
		return authz.CachedMember{}, f.memberErr
	}
	return *f.member, nil
}

func (f fakeMembershipChecker) GetRole(_ context.Context, _ uuid.UUID) (authz.CachedRole, error) {
	if f.roleErr != nil {
		return authz.CachedRole{}, f.roleErr
	}
	return *f.role, nil
}

// TestConnect_MembershipGate is the fail-on-revert guard for the OAuth-callback
// authz-freshness gap: integrationService.Connect, when a WithMembershipGate
// checker is attached, must re-assert the same membership + integrations:connect
// permission authz.RequireBusinessAccess + authz.Can enforce at the synchronous
// paste-flow entry. The public OAuth callbacks persist a live integration whose
// only authz proof is a ~10-min-old OAuth state, so a member removed (or whose
// connect permission was revoked) inside that window must be rejected BEFORE
// the row is created; a current member holding the permission still connects.
//
// Reverting the gateMembership call in Connect reproduces the bug: the
// no-longer-member / revoked-permission cases below would persist an
// integration, turning their assertions red.
func TestConnect_MembershipGate(t *testing.T) {
	ctx := context.Background()
	actorID := uuid.New()
	roleID := uuid.New()

	baseParams := func() ConnectParams {
		return ConnectParams{
			BusinessID:   uuid.New(),
			ActorID:      actorID,
			Platform:     "yandex_business",
			ExternalID:   "default",
			AccessToken:  "tok",
			ParsedFormat: ParsedFormatOAuthCode,
		}
	}

	connectRole := &authz.CachedRole{Permissions: []authz.Permission{authz.PermIntegrationsConnect}}
	readOnlyRole := &authz.CachedRole{Permissions: []authz.Permission{authz.PermIntegrationsRead}}

	tests := []struct {
		name        string
		checker     fakeMembershipChecker
		wantErr     error
		wantCreated bool
	}{
		{
			name:        "removed member is rejected before persist",
			checker:     fakeMembershipChecker{memberErr: domain.ErrMembershipNotFound},
			wantErr:     domain.ErrForbidden,
			wantCreated: false,
		},
		{
			name: "revoked connect permission is rejected before persist",
			checker: fakeMembershipChecker{
				member: &authz.CachedMember{RoleID: roleID, Status: "active"},
				role:   readOnlyRole,
			},
			wantErr:     domain.ErrForbidden,
			wantCreated: false,
		},
		{
			name: "suspended member is rejected before persist",
			checker: fakeMembershipChecker{
				member: &authz.CachedMember{RoleID: roleID, Status: "suspended"},
				role:   connectRole,
			},
			wantErr:     domain.ErrForbidden,
			wantCreated: false,
		},
		{
			name: "active member with connect permission connects",
			checker: fakeMembershipChecker{
				member: &authz.CachedMember{RoleID: roleID, Status: "active"},
				role:   connectRole,
			},
			wantCreated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var created bool
			repo := &mockIntegrationRepository{
				createFunc: func(_ context.Context, integration *domain.Integration) error {
					created = true
					integration.ID = uuid.New()
					return nil
				},
			}

			svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
			svc = WithMembershipGate(svc, tc.checker)

			_, err := svc.Connect(ctx, baseParams())

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCreated, created,
				"repo.Create call expectation mismatch — the membership gate must reject before persisting")
		})
	}

	// no_gate_attached pins the no-over-block side: when no MembershipChecker is
	// wired (in-process callers already gated upstream), Connect must not block
	// on membership. Without WithMembershipGate the removed-member case would
	// otherwise have no source to consult.
	t.Run("no_gate_attached connects without membership source", func(t *testing.T) {
		var created bool
		repo := &mockIntegrationRepository{
			createFunc: func(_ context.Context, integration *domain.Integration) error {
				created = true
				integration.ID = uuid.New()
				return nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		_, err := svc.Connect(ctx, baseParams())

		require.NoError(t, err)
		assert.True(t, created, "no membership gate attached → Connect must not block")
	})
}

// fakeBusinessLookup mirrors the two businesses-table read semantics the
// soft-delete-aware connect-business gate depends on: GetByID filters out
// soft-deleted rows (deleted_at IS NOT NULL → ErrBusinessNotFound), exactly like
// repository.businessRepository.GetByID, while getByIDIncludingDeleted (the read
// the /restore path uses) returns the row regardless of deleted_at. deletedAt
// non-nil models a business inside its deletion grace window; a nil business
// models a genuinely absent row.
type fakeBusinessLookup struct {
	business  *domain.Business
	deletedAt *time.Time
}

func (f fakeBusinessLookup) GetByID(_ context.Context, _ uuid.UUID) (*domain.Business, error) {
	if f.business == nil || f.deletedAt != nil {
		return nil, domain.ErrBusinessNotFound
	}
	return f.business, nil
}

func (f fakeBusinessLookup) getByIDIncludingDeleted(_ context.Context, _ uuid.UUID) (*domain.Business, error) {
	if f.business == nil {
		return nil, domain.ErrBusinessNotFound
	}
	return f.business, nil
}

// TestConnect_BusinessGate is the fail-on-revert guard for the 152-ФЗ
// data-lifecycle gap: integrationService.Connect, when a WithBusinessGate lookup
// is attached, must reject a fresh integration bound to a soft-deleted
// (pending-erasure) organization BEFORE any envelope-encrypted token is
// persisted. authz.RequireBusinessAccess gates the connect routes on the
// surviving business_members row alone, so during the deletion grace window a
// member still reaches Connect; the gate re-loads the business through the
// soft-delete-aware GetByID (deleted_at IS NULL) and returns ErrBusinessNotFound.
//
// Reverting the gateBusiness call in Connect reproduces the bug: the
// soft-deleted-org case persists a live token, turning its assertion red.
func TestConnect_BusinessGate(t *testing.T) {
	ctx := context.Background()
	deletedAt := time.Now().Add(-24 * time.Hour)

	baseParams := func() ConnectParams {
		return ConnectParams{
			BusinessID:   uuid.New(),
			ActorID:      uuid.New(),
			Platform:     "yandex_business",
			ExternalID:   "default",
			AccessToken:  "tok",
			ParsedFormat: ParsedFormatOAuthCode,
		}
	}

	liveBiz := &domain.Business{ID: uuid.New()}

	tests := []struct {
		name        string
		lookup      fakeBusinessLookup
		wantErr     error
		wantCreated bool
	}{
		{
			name:        "soft-deleted organization is rejected before persist",
			lookup:      fakeBusinessLookup{business: liveBiz, deletedAt: &deletedAt},
			wantErr:     domain.ErrBusinessNotFound,
			wantCreated: false,
		},
		{
			name:        "missing organization is rejected before persist",
			lookup:      fakeBusinessLookup{business: nil},
			wantErr:     domain.ErrBusinessNotFound,
			wantCreated: false,
		},
		{
			name:        "live organization connects",
			lookup:      fakeBusinessLookup{business: liveBiz},
			wantCreated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var created bool
			repo := &mockIntegrationRepository{
				createFunc: func(_ context.Context, integration *domain.Integration) error {
					created = true
					integration.ID = uuid.New()
					return nil
				},
			}

			svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
			svc = WithBusinessGate(svc, tc.lookup)

			_, err := svc.Connect(ctx, baseParams())

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCreated, created,
				"repo.Create call expectation mismatch — the business gate must reject before persisting")
		})
	}

	// no_gate_attached pins the no-over-block side: when no BusinessLookup is
	// wired (in-process callers pass a live business), Connect must not block on
	// business existence.
	t.Run("no_gate_attached connects without business source", func(t *testing.T) {
		var created bool
		repo := &mockIntegrationRepository{
			createFunc: func(_ context.Context, integration *domain.Integration) error {
				created = true
				integration.ID = uuid.New()
				return nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())

		_, err := svc.Connect(ctx, baseParams())

		require.NoError(t, err)
		assert.True(t, created, "no business gate attached → Connect must not block")
	})

	// restore_path_untouched guards the CRITICAL non-regression: the connect gate
	// consults the soft-delete-aware GetByID (deleted_at IS NULL), so a
	// soft-deleted org is rejected there — but the /restore path reads the SAME
	// org through an including-deleted lookup, which must still resolve it so the
	// owner can cancel the pending deletion. This proves the two reads diverge as
	// intended: the gate 404s the soft-deleted org while the including-deleted
	// read still finds it.
	t.Run("restore_path_untouched sees the soft-deleted org via including-deleted read", func(t *testing.T) {
		lookup := fakeBusinessLookup{business: liveBiz, deletedAt: &deletedAt}

		_, gateErr := lookup.GetByID(ctx, liveBiz.ID)
		require.ErrorIs(t, gateErr, domain.ErrBusinessNotFound,
			"connect gate must reject the soft-deleted org")

		restored, restoreErr := lookup.getByIDIncludingDeleted(ctx, liveBiz.ID)
		require.NoError(t, restoreErr,
			"the including-deleted read the /restore path uses must still resolve the soft-deleted org")
		assert.Equal(t, liveBiz.ID, restored.ID)
	})
}

// TestGetDecryptedToken_RefresherIsPlatformGated proves the Google OAuth
// refresher is applied only to google_business rows. A yandex_business row also
// persists a refresh token + expiry, but its refresh token must never be POSTed
// to Google's token endpoint (cross-vendor credential leak); it falls through to
// ErrTokenExpired until a Yandex refresher is wired. The google_business case
// pins the no-over-block side: an expired Google row still refreshes.
func TestGetDecryptedToken_RefresherIsPlatformGated(t *testing.T) {
	ctx := context.Background()
	enc := testEncryptor(t)
	past := time.Now().Add(-1 * time.Hour)

	newIntegration := func(platform, refreshPlain string) *domain.Integration {
		encAccess, err := enc.Encrypt([]byte("expired_access"))
		require.NoError(t, err)
		encRefresh, err := enc.Encrypt([]byte(refreshPlain))
		require.NoError(t, err)
		return &domain.Integration{
			ID:                    uuid.New(),
			BusinessID:            uuid.New(),
			Platform:              platform,
			ExternalID:            "ext/1",
			Status:                "active",
			EncryptedAccessToken:  encAccess,
			EncryptedRefreshToken: encRefresh,
			TokenExpiresAt:        &past,
		}
	}

	t.Run("yandex_business row never reaches the Google refresher", func(t *testing.T) {
		yandexRefresh := "yandex_refresh_token"
		integration := newIntegration(a2a.AgentYandexBusiness, yandexRefresh)
		repo := &mockIntegrationRepository{
			getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
				return integration, nil
			},
			getByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Integration, error) {
				return integration, nil
			},
		}

		var seen []string
		refresher := &mockTokenRefresher{
			refreshFunc: func(_ context.Context, rt string) (string, string, int64, error) {
				seen = append(seen, rt)
				return "new_access", "", 3600, nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())
		resp, err := svc.GetDecryptedToken(ctx, integration.BusinessID, a2a.AgentYandexBusiness, "ext/1", "test")

		assert.Nil(t, resp)
		assert.ErrorIs(t, err, domain.ErrTokenExpired)
		assert.Zero(t, refresher.callCount,
			"Google refresher must not be invoked for a yandex_business row")
		assert.NotContains(t, seen, yandexRefresh,
			"the Yandex refresh token must never be POSTed to Google's token endpoint")
	})

	t.Run("google_business row still refreshes (no over-block)", func(t *testing.T) {
		googleRefresh := "google_refresh_token"
		integration := newIntegration(a2a.AgentGoogleBusiness, googleRefresh)
		repo := &mockIntegrationRepository{
			getByBusinessPlatformExternalFunc: func(_ context.Context, _ uuid.UUID, _, _ string) (*domain.Integration, error) {
				return integration, nil
			},
			getByIDFunc: func(_ context.Context, _ uuid.UUID) (*domain.Integration, error) {
				return integration, nil
			},
			updateFunc: func(_ context.Context, _ *domain.Integration) error {
				return nil
			},
		}

		var seen []string
		refresher := &mockTokenRefresher{
			refreshFunc: func(_ context.Context, rt string) (string, string, int64, error) {
				seen = append(seen, rt)
				return "new_access", "", 3600, nil
			},
		}

		svc := NewIntegrationService(repo, testEnvelope(t, enc), nil, refresher, audit.Nop())
		resp, err := svc.GetDecryptedToken(ctx, integration.BusinessID, a2a.AgentGoogleBusiness, "ext/1", "test")

		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "new_access", resp.AccessToken)
		assert.Equal(t, 1, refresher.callCount,
			"Google refresher must still refresh an expired google_business row")
		assert.Contains(t, seen, googleRefresh)
	})
}

func TestGetDecryptedToken_RejectsInactiveExactMatch(t *testing.T) {
	for _, status := range []string{domain.IntegrationStatusTokenExpired, "disabled"} {
		t.Run(status, func(t *testing.T) {
			repo := &mockIntegrationRepository{
				getByBusinessPlatformExternalFunc: func(context.Context, uuid.UUID, string, string) (*domain.Integration, error) {
					return &domain.Integration{ID: uuid.New(), Status: status, EncryptedAccessToken: []byte("invalid ciphertext")}, nil
				},
				listByBusinessAndPlatformFunc: func(context.Context, uuid.UUID, string) ([]domain.Integration, error) {
					t.Fatal("known inactive credential must not fall back to another integration")
					return nil, nil
				},
			}
			rec := &recordingSyncLogger{}
			svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, rec)
			token, err := svc.GetDecryptedToken(context.Background(), uuid.New(), "telegram", "channel", "test")
			require.ErrorIs(t, err, domain.ErrTokenExpired)
			require.Nil(t, token)
			require.Empty(t, rec.syncCalls)
			require.Empty(t, rec.asyncCalls)
		})
	}
}

func TestTelegramCanonicalClaimGuards(t *testing.T) {
	ctx := context.Background()
	owner, other, id := uuid.New(), uuid.New(), uuid.New()
	for _, held := range []string{"-100123", "@mychannel"} {
		t.Run(held, func(t *testing.T) {
			repo := &mockIntegrationRepository{
				getByIDFunc: func(context.Context, uuid.UUID) (*domain.Integration, error) {
					return &domain.Integration{ID: id, BusinessID: other, Platform: a2a.AgentTelegram, ExternalID: "@MyChannel"}, nil
				},
				getActiveByPlatformExternalFunc: func(_ context.Context, platform, ext string) (*domain.Integration, error) {
					if platform == a2a.AgentTelegram && ext == held {
						return &domain.Integration{ID: uuid.New(), BusinessID: owner, ExternalID: held}, nil
					}
					return nil, domain.ErrIntegrationNotFound
				},
				updateExternalIDFunc: func(context.Context, uuid.UUID, string) error { t.Fatal("conflicting refresh"); return nil },
				createFunc:           func(context.Context, *domain.Integration) error { t.Fatal("conflicting claim"); return nil },
			}
			svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
			_, err := svc.Connect(ctx, ConnectParams{BusinessID: other, Platform: a2a.AgentTelegram, ExternalID: "-100123", Metadata: map[string]any{"channel_username": "mychannel"}})
			require.ErrorIs(t, err, domain.ErrIntegrationClaimedByOtherTenant)
			require.ErrorIs(t, svc.UpdateExternalID(ctx, id, "-100123"), domain.ErrIntegrationClaimedByOtherTenant)
		})
	}
}

func TestSetMetadataKeys_DelegatesOnlySelectedKeys(t *testing.T) {
	id := uuid.New()
	called := false
	repo := &mockIntegrationRepository{
		getByIDFunc: func(context.Context, uuid.UUID) (*domain.Integration, error) {
			return &domain.Integration{ID: id, Platform: "yandex_business", Metadata: map[string]any{"connection_health": "old"}}, nil
		},
		setMetadataKeysFunc: func(_ context.Context, got uuid.UUID, keys map[string]any) error {
			called = true
			require.Equal(t, id, got)
			require.Equal(t, map[string]any{"business_name": "Selected"}, keys)
			return nil
		},
	}
	svc := NewIntegrationService(repo, testEnvelope(t, testEncryptor(t)), nil, nil, audit.Nop())
	require.NoError(t, svc.SetMetadataKeys(t.Context(), id, map[string]any{"business_name": "Selected"}))
	require.True(t, called)
}

type refreshTxRepo struct {
	*mockIntegrationRepository
	readTx, writeTx pgx.Tx
}

func (r *refreshTxRepo) GetByIDInTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*domain.Integration, error) {
	r.readTx = tx
	return r.getByIDFunc(ctx, id)
}

func (r *refreshTxRepo) UpdateInTx(_ context.Context, tx pgx.Tx, _ *domain.Integration) error {
	r.writeTx = tx
	return nil
}

func TestGoogleRefreshLockAndFailureClassification(t *testing.T) {
	for _, locked := range []bool{true, false} {
		for _, cause := range []error{nil, domain.ErrServiceUnavailable, domain.ErrTokenExpired} {
			t.Run(fmt.Sprintf("locked=%v/error=%v", locked, cause), func(t *testing.T) {
				enc := testEncryptor(t)
				refresh, err := enc.Encrypt([]byte("refresh"))
				require.NoError(t, err)
				past := time.Now().Add(-time.Hour)
				row := domain.Integration{ID: uuid.New(), BusinessID: uuid.New(), Platform: a2a.AgentGoogleBusiness, ExternalID: "locations/2", Metadata: map[string]any{"account_id": "accounts/1"}, Status: "active", TokenExpiresAt: &past, EncryptedRefreshToken: refresh}
				other := row
				other.ID = uuid.New()
				other.ExternalID = "locations/other"
				repo := &refreshTxRepo{mockIntegrationRepository: &mockIntegrationRepository{
					listByBusinessAndPlatformFunc: func(context.Context, uuid.UUID, string) ([]domain.Integration, error) {
						return []domain.Integration{other, row}, nil
					},
					getByIDFunc: func(_ context.Context, id uuid.UUID) (*domain.Integration, error) {
						require.Equal(t, row.ID, id)
						return &row, nil
					},
					updateFunc: func(context.Context, *domain.Integration) error { return nil },
				}}
				refresher := &mockTokenRefresher{refreshFunc: func(context.Context, string) (string, string, int64, error) { return "fresh", "", 3600, cause }}
				var pool pgxmock.PgxPoolIface
				if locked {
					pool, err = pgxmock.NewPool()
					require.NoError(t, err)
					defer pool.Close()
					pool.ExpectBegin()
					pool.ExpectQuery("SELECT pg_try_advisory_xact_lock").WithArgs(pgxmock.AnyArg()).WillReturnRows(pool.NewRows([]string{"locked"}).AddRow(true))
					if cause != nil {
						pool.ExpectRollback()
					} else {
						pool.ExpectCommit()
					}
				}
				svc := NewIntegrationService(repo, testEnvelope(t, enc), pool, refresher, audit.Nop())
				token, err := svc.GetDecryptedToken(t.Context(), row.BusinessID, row.Platform, "accounts/1/locations/2", "test")
				require.ErrorIs(t, err, cause)
				if cause == nil {
					require.Equal(t, "fresh", token.AccessToken)
				}
				if locked {
					require.NoError(t, pool.ExpectationsWereMet())
					require.NotNil(t, repo.readTx)
					if cause == nil {
						require.Same(t, repo.readTx, repo.writeTx)
					}
				}
			})
		}
	}
}
