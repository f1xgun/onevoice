package a2a_test

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/f1xgun/onevoice/pkg/a2a"
	"github.com/f1xgun/onevoice/pkg/agentbase"
	"github.com/f1xgun/onevoice/pkg/tokenclient"
)

// Compile-time check that NATSTransport implements Transport.
var _ a2a.Transport = (*a2a.NATSTransport)(nil)

func TestNATSTransport_ImplementsTransport(t *testing.T) {
	assert.NotNil(t, new(a2a.NATSTransport))
}

func TestNATSTransport_ReplicasShareTaskQueue(t *testing.T) {
	srv, err := server.NewServer(&server.Options{DontListen: true, NoSigs: true})
	require.NoError(t, err)
	srv.Start()
	defer srv.Shutdown()
	nc, err := nats.Connect("", nats.InProcessServer(srv))
	require.NoError(t, err)
	defer nc.Close()
	var calls, revocations atomic.Int32
	subject := a2a.Subject(a2a.AgentVK)
	for range 2 {
		tc, err := tokenclient.New("", http.DefaultClient)
		require.NoError(t, err)
		_, err = agentbase.NewRevokeSubscriber(nc, tc, a2a.AgentVK, agentbase.WithRevokeHook(func(string) { revocations.Add(1) }))
		require.NoError(t, err)
		transport := a2a.NewNATSTransport(nc)
		require.NoError(t, transport.Subscribe(subject, func(string, string, []byte) { calls.Add(1) }))
	}
	require.NoError(t, nc.Publish(subject, nil))
	require.NoError(t, nc.Publish("integrations.revoked.vk.biz", nil))
	require.NoError(t, nc.Flush())
	done := make(chan struct{})
	require.NoError(t, nc.Barrier(func() { close(done) }))
	select {
	case <-done:
		require.Equal(t, int32(1), calls.Load())
		require.Equal(t, int32(2), revocations.Load())
	case <-time.After(time.Second):
		t.Fatal("NATS callbacks did not finish")
	}
}
