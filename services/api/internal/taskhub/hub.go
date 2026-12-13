// Package taskhub implements a pub/sub hub with optional NATS fan-out for agent task events.
// Subscribers are scoped per business; publishers emit created/updated events
// that the SSE handler forwards to connected clients.
package taskhub

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/nats-io/nats.go"

	"github.com/f1xgun/onevoice/pkg/domain"
)

// Event kinds.
const (
	KindCreated = "task.created"
	KindUpdated = "task.updated"
)

// Event is a single task lifecycle notification.
type Event struct {
	Kind string           `json:"kind"`
	Task domain.AgentTask `json:"task"`
}

// subscriberBuffer is the per-subscriber channel capacity. Sized so a transient
// burst (e.g. rapid tool_call/tool_result pairs) does not block publishers.
const subscriberBuffer = 64

// Hub multiplexes events from publishers to per-business subscribers.
type Hub struct {
	nc   *nats.Conn
	mu   sync.RWMutex
	subs map[string]map[*subscription]struct{}
}

type subscription struct {
	ch chan Event
}

// New creates an empty Hub.
func New() *Hub {
	return &Hub{subs: make(map[string]map[*subscription]struct{})}
}

// Subscribe registers a new subscriber for the given businessID.
// The caller reads from the returned channel until unsub is called.
// After unsub, the channel is closed and must not be read from again.
func (h *Hub) Subscribe(businessID string) (events <-chan Event, unsub func()) {
	sub := &subscription{ch: make(chan Event, subscriberBuffer)}

	h.mu.Lock()
	if _, ok := h.subs[businessID]; !ok {
		h.subs[businessID] = make(map[*subscription]struct{})
	}
	h.subs[businessID][sub] = struct{}{}
	h.mu.Unlock()

	events = sub.ch
	unsub = func() {
		h.mu.Lock()
		if set, ok := h.subs[businessID]; ok {
			if _, exists := set[sub]; exists {
				delete(set, sub)
				close(sub.ch)
				if len(set) == 0 {
					delete(h.subs, businessID)
				}
			}
		}
		h.mu.Unlock()
	}
	return events, unsub
}

// Publish sends an event to all subscribers of businessID. The call never
// blocks — if a subscriber's buffer is full, the event is dropped for that
// subscriber and a warning is logged. Slow clients must reconcile via REST.
//
// The read lock is held across the sends. The sends are non-blocking (the
// default branch), so the publisher never blocks while holding the lock, and
// a concurrent unsub (which needs the write lock) cannot close a subscriber's
// channel mid-send.
func (h *Hub) Publish(businessID string, ev Event) {
	h.mu.RLock()
	nc := h.nc
	h.mu.RUnlock()
	if nc != nil && nc.IsConnected() && businessID != "" && !strings.ContainsAny(businessID, ".*> \t\r\n") {
		data, err := json.Marshal(envelope{BusinessID: businessID, Event: ev})
		if err == nil && nc.Publish(taskSubject+businessID, data) == nil {
			return
		}
	}
	h.publishLocal(businessID, ev)
}

func (h *Hub) publishLocal(businessID string, ev Event) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for s := range h.subs[businessID] {
		select {
		case s.ch <- ev:
		default:
			slog.Warn("taskhub: dropped event, subscriber channel full",
				"business_id", businessID,
				"kind", ev.Kind,
				"task_id", ev.Task.ID,
			)
		}
	}
}

const taskSubject = "tasks.events."

type envelope struct {
	BusinessID string `json:"business_id"`
	Event      Event  `json:"event"`
}

// AttachNATS uses a plain subscription so each replica, including the sender,
// receives one copy. The returned function detaches just this subscription.
func (h *Hub) AttachNATS(nc *nats.Conn) (func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if nc == nil || h.nc != nil {
		return nil, fmt.Errorf("invalid task hub connection")
	}
	sub, err := nc.Subscribe(taskSubject+"*", h.receive)
	if err != nil {
		return nil, fmt.Errorf("subscribe task hub: %w", err)
	}
	h.nc = nc
	return sync.OnceFunc(func() {
		h.mu.Lock()
		h.nc = nil
		h.mu.Unlock()
		if err := sub.Unsubscribe(); err != nil {
			slog.Warn("unsubscribe task hub", "error", err)
		}
	}), nil
}

func (h *Hub) receive(msg *nats.Msg) {
	var e envelope
	if json.Unmarshal(msg.Data, &e) != nil || e.BusinessID == "" || msg.Subject != taskSubject+e.BusinessID || e.Event.Task.BusinessID != e.BusinessID {
		return
	}
	h.publishLocal(e.BusinessID, e.Event)
}
