package taskhub

import (
	"encoding/json"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/domain"
)

func TestFanoutRoutesEachReplicaAndRejectsForeignEnvelope(t *testing.T) {
	event := Event{Kind: KindUpdated, Task: domain.AgentTask{ID: "task", BusinessID: "biz"}}
	data, err := json.Marshal(envelope{BusinessID: "biz", Event: event})
	require.NoError(t, err)
	for _, hub := range []*Hub{New(), New()} {
		events, stop := hub.Subscribe("biz")
		other, stopOther := hub.Subscribe("other")
		hub.receive(&nats.Msg{Subject: "tasks.events.other", Data: data})
		hub.receive(&nats.Msg{Subject: "tasks.events.biz", Data: data})
		require.Len(t, events, 1)
		require.Equal(t, event, <-events)
		require.Empty(t, other)
		stop()
		stopOther()
	}
}
