package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/f1xgun/onevoice/pkg/domain"
	"github.com/f1xgun/onevoice/services/api/internal/storage"
)

// PostService defines the interface for post operations
type PostService interface {
	ScheduleApproved(ctx context.Context, in ApprovedPostSchedule) (*ApprovedScheduleResult, error)
	Schedule(ctx context.Context, businessID uuid.UUID, externalID, content string, mediaURLs []string, at time.Time) (*domain.Post, error)
	Reschedule(ctx context.Context, businessID uuid.UUID, id string, at *time.Time, content *string) (*domain.Post, error)
	PublishDue(ctx context.Context) (int, error)
	Mutate(ctx context.Context, businessID uuid.UUID, id, action string, content *string) (*domain.Post, error)
	List(ctx context.Context, businessID uuid.UUID, filter domain.PostFilter) ([]domain.Post, int, error)
	GetByID(ctx context.Context, businessID uuid.UUID, id string) (*domain.Post, error)
}

type postService struct {
	business          BusinessService
	attachmentStorage storage.Uploader
	repo              domain.PostRepository
	dispatch          natsRequester
	integrations      domain.IntegrationRepository
	pending           domain.PendingToolCallRepository
	conversations     domain.ConversationRepository
}

// Compile-time check that postService implements PostService
var _ PostService = (*postService)(nil)

// NewPostService creates a new post service instance
func NewPostService(repo domain.PostRepository, business BusinessService) PostService {
	return &postService{
		repo:     repo,
		business: business,
	}
}

func (s *postService) List(ctx context.Context, businessID uuid.UUID, filter domain.PostFilter) ([]domain.Post, int, error) {
	posts, total, err := s.repo.ListByBusinessID(ctx, businessID.String(), filter)
	if err != nil {
		return nil, 0, fmt.Errorf("list posts: %w", err)
	}

	return posts, total, nil
}

func (s *postService) GetByID(ctx context.Context, businessID uuid.UUID, id string) (*domain.Post, error) {
	post, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get post: %w", err)
	}

	if post.BusinessID != businessID.String() {
		return nil, domain.ErrPostNotFound
	}

	return post, nil
}
