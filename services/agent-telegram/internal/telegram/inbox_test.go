package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInboxReplayRetentionAndOffset(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { require.NoError(t, client.Close()) }()
	for name, c := range map[string]*redis.Client{"memory": nil, "redis": client} {
		t.Run(name, func(t *testing.T) {
			box := NewCommentInbox(c)
			start, err := box.Offset(ctx)
			require.NoError(t, err)
			assert.Zero(t, start)
			for i := 1; i <= 201; i++ {
				row := map[string]any{"id": fmt.Sprintf("-11_%d", i), "message_id": i, "text": "original"}
				require.NoError(t, box.Store(ctx, -11, row))
				row["text"] = "replay"
				require.NoError(t, box.Store(ctx, -11, row))
			}
			require.NoError(t, box.SaveOffset(ctx, 300))
			if c != nil {
				box = NewCommentInbox(c)
			}
			for range 2 {
				rows, err := box.List(ctx, -11, 500)
				require.NoError(t, err)
				require.Len(t, rows, 200)
				assert.Equal(t, "-11_201", rows[0]["id"])
				assert.Equal(t, "-11_2", rows[199]["id"])
				rows[0]["id"] = "mutated"
			}
			if c != nil {
				server.FastForward(14 * 24 * time.Hour)
				rows, err := box.List(ctx, -11, 1)
				require.NoError(t, err)
				assert.Empty(t, rows)
			}
			offset, err := box.Offset(ctx)
			require.NoError(t, err)
			assert.Equal(t, 300, offset)
		})
	}
}

type failFirstStore struct {
	CommentInbox
	failed bool
}

func (b *failFirstStore) Store(ctx context.Context, id int64, row map[string]any) error {
	if !b.failed {
		b.failed = true
		return errors.New("store failed")
	}
	return b.CommentInbox.Store(ctx, id, row)
}

func TestPollUpdates_InterleavedAndRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	box := &failFirstStore{CommentInbox: NewCommentInbox(nil)}
	require.NoError(t, box.SaveOffset(ctx, 9))
	var calls atomic.Int32
	srv := newMockTelegramServer(t, func(w http.ResponseWriter, r *http.Request) {
		var allowed []string
		assert.NoError(t, json.Unmarshal([]byte(r.FormValue("allowed_updates")), &allowed))
		assert.ElementsMatch(t, []string{"callback_query", "message"}, allowed)
		if calls.Add(1) >= 3 {
			assert.Equal(t, "18", r.FormValue("offset"))
			cancel()
			_, _ = fmt.Fprint(w, `{"ok":true,"result":[]}`)
			return
		}
		assert.Equal(t, "9", r.FormValue("offset"))
		_, _ = fmt.Fprint(w, `{"ok":true,"result":[
   {"update_id":9,"message":{"message_id":2,"chat":{"type":"supergroup","id":-11},"text":"review","reply_to_message":{"is_automatic_forward":true,"sender_chat":{"id":-1},"forward_from_message_id":55}}},
   {"update_id":10,"callback_query":{"id":"q","from":{"id":42},"data":"ok","message":{"chat":{"id":9}}}},
   {"update_id":11,"message":{"chat":{"type":"private","id":9},"from":{"id":9,"username":"u"},"text":"/start abc"}},
   {"update_id":12,"message":{"chat":{"type":"private","id":9},"text":"secret"}},
   {"update_id":13,"message":{"chat":{"type":"group","id":-11},"from":{"id":9},"text":"/start ignored"}},
   {"update_id":14,"message":{"chat":{"id":-11},"is_automatic_forward":true,"text":"post"}},
   {"update_id":15,"message":{"chat":{"id":-11},"sender_chat":{"id":-11},"text":"own"}},
   {"update_id":16,"message":{"text":"missing chat"}},
   {"update_id":17,"channel_post":{"message_id":4,"chat":{"type":"channel","id":-12},"caption":"photo"}}
  ]}`)
	})
	defer srv.Close()
	var callbacks []CallbackEvent
	var starts []StartEvent
	err := newTestBot(t, srv).PollUpdates(ctx, box, func(ev CallbackEvent) error {
		callbacks = append(callbacks, ev)
		return nil
	}, func(ev StartEvent) error {
		starts = append(starts, ev)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, callbacks, 2)
	assert.Equal(t, CallbackEvent{QueryID: "q", FromID: 42, Data: "ok", ChatID: 9}, callbacks[0])
	require.Len(t, starts, 2)
	for _, start := range starts {
		assert.Equal(t, StartEvent{FromID: 9, Username: "u", Token: "abc"}, start)
	}
	rows, err := box.List(context.Background(), -11, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.EqualValues(t, -1, rows[0]["channel_id"])
	assert.EqualValues(t, 55, rows[0]["channel_post_id"])
	private, err := box.List(context.Background(), 9, 10)
	require.NoError(t, err)
	assert.Empty(t, private)
	channel, err := box.List(context.Background(), -12, 10)
	require.NoError(t, err)
	assert.Empty(t, channel, "admin channel_post broadcasts must never be ingested as customer reviews")
}

func TestDispatchFailureKeepsOffset(t *testing.T) {
	ctx := context.Background()
	inbox := NewCommentInbox(nil)
	failure := errors.New("NATS unavailable")
	user := &tgbotapi.User{ID: 42}
	for _, u := range []tgbotapi.Update{
		{UpdateID: 1, CallbackQuery: &tgbotapi.CallbackQuery{From: user}},
		{UpdateID: 2, Message: &tgbotapi.Message{From: user, Chat: &tgbotapi.Chat{Type: "private"}, Text: "/start token"}},
	} {
		err := dispatchBatch(ctx, []tgbotapi.Update{u}, inbox, func(CallbackEvent) error { return failure }, func(StartEvent) error { return failure })
		require.ErrorIs(t, err, failure)
		offset, err := inbox.Offset(ctx)
		require.NoError(t, err)
		require.Zero(t, offset)
	}
}
