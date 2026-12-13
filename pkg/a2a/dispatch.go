package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	natslib "github.com/nats-io/nats.go"
)

// MsgRequester is the request/reply subset of *nats.Conn.
type MsgRequester interface {
	RequestMsgWithContext(ctx context.Context, msg *natslib.Msg) (*natslib.Msg, error)
}

// The raw publisher and checked dispatch historically label failures differently.
type requestError struct {
	op, dispatchOp string
	err            error
}

func (e *requestError) Error() string { return e.op + ": " + e.err.Error() }
func (e *requestError) Unwrap() error { return e.err }

// RequestTool returns the decoded reply, leaving agent failures for the caller
// to interpret. A non-positive timeout uses the caller's context unchanged.
func RequestTool(ctx context.Context, nc MsgRequester, subject string, req ToolRequest, timeout time.Duration) (*ToolResponse, error) {
	if nc == nil {
		return nil, errors.New("nil NATS requester")
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if dl, ok := ctx.Deadline(); ok && req.Deadline == nil {
		req.Deadline = &dl
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	msg, err := nc.RequestMsgWithContext(ctx, &natslib.Msg{Subject: subject, Data: data})
	if err != nil {
		return nil, &requestError{"nats request", "nats request to " + subject, err}
	}
	if msg == nil {
		return nil, errors.New("nil NATS reply")
	}

	var resp ToolResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return nil, &requestError{"unmarshal response", "decode agent response", err}
	}
	return &resp, nil
}

// ResponseError preserves the agent's classifier when a tool fails.
func ResponseError(resp *ToolResponse) error {
	if resp == nil {
		return errors.New("nil agent response")
	}
	if resp.Success {
		return nil
	}
	err := fmt.Errorf("agent error: %s", resp.Error)
	if resp.Code != "" {
		return NewCodedError(resp.Code, err)
	}
	return err
}

// DispatchTool keeps the agent's result even on failure, so callers can
// distinguish a rejected mutation from an uncertain outcome.
func DispatchTool(ctx context.Context, nc MsgRequester, subject string, req ToolRequest, timeout time.Duration) (ToolResponse, error) {
	resp, err := RequestTool(ctx, nc, subject, req, timeout)
	if err != nil {
		if e, ok := err.(*requestError); ok {
			return ToolResponse{}, fmt.Errorf("%s: %w", e.dispatchOp, e.err)
		}
		return ToolResponse{}, err
	}
	return *resp, ResponseError(resp)
}
