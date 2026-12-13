package a2a_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	natslib "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
)

type requesterFunc func(context.Context, *natslib.Msg) (*natslib.Msg, error)

func (f requesterFunc) RequestMsgWithContext(ctx context.Context, msg *natslib.Msg) (*natslib.Msg, error) {
	return f(ctx, msg)
}

func TestRequestTool(t *testing.T) {
	ctx := context.Background()
	const subject = "tasks.test"
	req := a2a.ToolRequest{TaskID: "id", BusinessID: "biz", Tool: "test__run", ApprovalID: "approval", Args: map[string]any{"strict_target": true}}

	t.Run("success", func(t *testing.T) {
		nc := requesterFunc(func(gotCtx context.Context, msg *natslib.Msg) (*natslib.Msg, error) {
			require.Equal(t, ctx, gotCtx)
			require.Equal(t, subject, msg.Subject)
			var got a2a.ToolRequest
			require.NoError(t, json.Unmarshal(msg.Data, &got))
			require.Equal(t, req, got)
			return &natslib.Msg{Data: []byte(`{"task_id":"id","success":true}`)}, nil
		})
		resp, err := a2a.RequestTool(ctx, nc, subject, req, 0)
		require.NoError(t, err)
		require.Equal(t, &a2a.ToolResponse{TaskID: "id", Success: true}, resp)
	})
	t.Run("explicit deadline survives transport timeout", func(t *testing.T) {
		explicit := time.Now().Add(time.Second)
		nc := requesterFunc(func(_ context.Context, msg *natslib.Msg) (*natslib.Msg, error) {
			var got a2a.ToolRequest
			require.NoError(t, json.Unmarshal(msg.Data, &got))
			require.NotNil(t, got.Deadline)
			require.True(t, got.Deadline.Equal(explicit))
			return &natslib.Msg{Data: []byte(`{"success":true}`)}, nil
		})
		_, err := a2a.RequestTool(ctx, nc, subject, a2a.ToolRequest{Deadline: &explicit}, time.Minute)
		require.NoError(t, err)
	})
	t.Run("nil requester", func(t *testing.T) {
		_, err := a2a.RequestTool(ctx, nil, subject, req, 0)
		require.ErrorContains(t, err, "nil NATS requester")
	})
	t.Run("transport error", func(t *testing.T) {
		offline := errors.New("offline")
		nc := requesterFunc(func(context.Context, *natslib.Msg) (*natslib.Msg, error) { return nil, offline })
		_, err := a2a.RequestTool(ctx, nc, subject, req, 0)
		require.ErrorIs(t, err, offline)
		require.EqualError(t, err, "nats request: offline")
		_, err = a2a.DispatchTool(ctx, nc, subject, req, 0)
		require.ErrorIs(t, err, offline)
		require.EqualError(t, err, "nats request to tasks.test: offline")
	})
	t.Run("bad JSON", func(t *testing.T) {
		nc := requesterFunc(func(context.Context, *natslib.Msg) (*natslib.Msg, error) {
			return &natslib.Msg{Data: []byte("{")}, nil
		})
		_, err := a2a.RequestTool(ctx, nc, subject, req, 0)
		require.ErrorContains(t, err, "unmarshal response:")
		_, err = a2a.DispatchTool(ctx, nc, subject, req, 0)
		require.ErrorContains(t, err, "decode agent response:")
	})
	t.Run("timeout", func(t *testing.T) {
		nc := requesterFunc(func(reqCtx context.Context, msg *natslib.Msg) (*natslib.Msg, error) {
			var got a2a.ToolRequest
			require.NoError(t, json.Unmarshal(msg.Data, &got))
			require.NotNil(t, got.Deadline)
			dl, ok := reqCtx.Deadline()
			require.True(t, got.Deadline.Equal(dl))
			require.True(t, ok)
			<-reqCtx.Done()
			return nil, reqCtx.Err()
		})
		_, err := a2a.RequestTool(ctx, nc, subject, req, time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestResponseError(t *testing.T) {
	require.NoError(t, a2a.ResponseError(&a2a.ToolResponse{Success: true}))
	require.Error(t, a2a.ResponseError(nil))
	for _, code := range []string{"", "integration_token_invalid"} {
		err := a2a.ResponseError(&a2a.ToolResponse{Error: "expired", Code: code})
		require.EqualError(t, err, "agent error: expired")
		require.Equal(t, code, a2a.CodeOf(err))
	}
}

func TestDispatchTool(t *testing.T) {
	for _, tc := range []struct {
		name, reply, code string
	}{
		{"success", `{"success":true,"result":{"saved":true}}`, ""},
		{"rejected", `{"code":"channel_not_found","error":"missing","result":{"mutation_rejected":true}}`, "channel_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nc := requesterFunc(func(ctx context.Context, msg *natslib.Msg) (*natslib.Msg, error) {
				var req a2a.ToolRequest
				require.NoError(t, json.Unmarshal(msg.Data, &req))
				dl, ok := ctx.Deadline()
				require.True(t, ok)
				require.NotNil(t, req.Deadline)
				require.True(t, req.Deadline.Equal(dl))
				return &natslib.Msg{Data: []byte(tc.reply)}, nil
			})
			resp, err := a2a.DispatchTool(context.Background(), nc, "tasks.test", a2a.ToolRequest{}, time.Second)
			if tc.code == "" {
				require.NoError(t, err)
				require.Equal(t, true, resp.Result["saved"])
				return
			}
			require.EqualError(t, err, "agent error: missing")
			require.Equal(t, tc.code, a2a.CodeOf(err))
			require.Equal(t, true, resp.Result["mutation_rejected"])
		})
	}
}
