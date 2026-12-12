package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	maxComments = 200
	commentTTL  = 14 * 24 * time.Hour
	offsetKey   = "tg:updates:offset"
)

// CommentInbox has one writer (the system bot) and non-destructive readers.
// The offset is the next update to request, never an in-flight batch.
type CommentInbox interface {
	Store(ctx context.Context, chatID int64, review map[string]any) error
	List(ctx context.Context, chatID int64, limit int) ([]map[string]any, error)
	Offset(ctx context.Context) (int, error)
	SaveOffset(ctx context.Context, next int) error
}

// NewCommentInbox selects memory only at startup. A running Redis inbox must
// report write failures so the poller cannot confirm an unpersisted batch.
func NewCommentInbox(client *redis.Client) CommentInbox {
	if client == nil {
		return &memoryInbox{chats: make(map[int64][]map[string]any)}
	}
	return redisInbox{client}
}

type redisInbox struct{ client *redis.Client }

func chatKey(id int64) string { return "tg:comments:chat:" + strconv.FormatInt(id, 10) }

func (b redisInbox) Store(ctx context.Context, chatID int64, review map[string]any) error {
	data, err := json.Marshal(review)
	if err != nil {
		return fmt.Errorf("encode comment: %w", err)
	}
	// Telegram's message ID is unique within the chat. Replace that score on
	// replay even if the author's display name has changed.
	id, ok := review["message_id"].(int)
	if !ok {
		return fmt.Errorf("missing Telegram message ID")
	}
	key := chatKey(chatID)
	_, err = b.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		score := strconv.Itoa(id)
		p.ZRemRangeByScore(ctx, key, score, score)
		p.ZAdd(ctx, key, redis.Z{Score: float64(id), Member: data})
		p.ZRemRangeByRank(ctx, key, 0, -maxComments-1)
		p.Expire(ctx, key, commentTTL)
		return nil
	})
	return err
}

func (b redisInbox) List(ctx context.Context, chatID int64, limit int) ([]map[string]any, error) {
	items, err := b.client.ZRevRange(ctx, chatKey(chatID), 0, int64(limit)-1).Result()
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, len(items))
	for i, data := range items {
		if err := json.Unmarshal([]byte(data), &rows[i]); err != nil {
			return nil, fmt.Errorf("decode comment: %w", err)
		}
	}
	return rows, nil
}

func (b redisInbox) Offset(ctx context.Context) (int, error) {
	n, err := b.client.Get(ctx, offsetKey).Int()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return n, err
}

func (b redisInbox) SaveOffset(ctx context.Context, next int) error {
	return b.client.Set(ctx, offsetKey, next, 0).Err()
}

type memoryInbox struct {
	mu    sync.Mutex
	chats map[int64][]map[string]any
	next  int
}

func (b *memoryInbox) Store(_ context.Context, chatID int64, review map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := b.chats[chatID]
	for i, row := range rows {
		if row["id"] == review["id"] {
			rows[i] = maps.Clone(review)
			return nil
		}
	}
	rows = append(rows, maps.Clone(review))
	b.chats[chatID] = rows[max(0, len(rows)-maxComments):]
	return nil
}

func (b *memoryInbox) List(_ context.Context, chatID int64, limit int) ([]map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := b.chats[chatID]
	result := make([]map[string]any, min(limit, len(rows)))
	for i := range result {
		result[i] = maps.Clone(rows[len(rows)-1-i])
	}
	return result, nil
}

func (b *memoryInbox) Offset(_ context.Context) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.next, nil
}

func (b *memoryInbox) SaveOffset(_ context.Context, next int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next = next
	return nil
}
