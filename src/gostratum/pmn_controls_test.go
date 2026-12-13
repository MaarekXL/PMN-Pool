package gostratum

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestPMNPeerSlots(t *testing.T) {
	cfg := DefaultConfig(zap.NewNop())
	cfg.MaxConnectionsPerIP = 1
	listener := NewListener(cfg)
	for _, test := range []struct{ first, same, other string }{
		{"192.0.2.1", "::ffff:192.0.2.1", "192.0.2.2"},
		{"2001:db8:0:1::1", "2001:db8:0:1::2", "2001:db8:0:2::1"},
	} {
		release, ok := listener.reservePeer(test.first)
		if !ok {
			t.Fatalf("initial address %s was refused", test.first)
		}
		if _, ok := listener.reservePeer(test.same); ok {
			t.Fatal("the same peer group obtained an extra slot")
		}
		other, ok := listener.reservePeer(test.other)
		if !ok {
			t.Fatal("an unrelated peer group should have a slot")
		}
		other()
		release()
		resumed, ok := listener.reservePeer(test.same)
		if !ok {
			t.Fatal("released peer slot was not recycled")
		}
		resumed()
	}
	if len(listener.peers) != 0 {
		t.Fatal("inactive addresses remained in the peer counter")
	}
}

func TestPMNIdleSessionEnds(t *testing.T) {
	cfg := DefaultConfig(zap.NewNop())
	cfg.IdleTimeout = 30 * time.Millisecond
	listener := NewListener(cfg)
	parent, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx, conn := NewMockContext(parent, zap.NewNop(), nil)
	defer conn.Close()
	ctx.PublicPool = true
	ctx.MarkAuthorized()
	if err := spawnClientListener(ctx, conn, listener); err == nil || !strings.Contains(err.Error(), "idle deadline") {
		t.Fatalf("expected the public session to reach its idle deadline, got %v", err)
	}
}

func TestPMNRequestIDTypes(t *testing.T) {
	for _, id := range []any{nil, json.Number("9007199254740993"), "worker-auth"} {
		if !validPublicRequestID(id) {
			t.Fatalf("regular request ID %v was rejected", id)
		}
	}
	for _, id := range []any{true, []any{1}, strings.Repeat("a", 129)} {
		if validPublicRequestID(id) {
			t.Fatalf("nonconforming request ID %v was accepted", id)
		}
	}
}

func TestPMNFrameBudgetIsSharedAndReleased(t *testing.T) {
	const line = `{"id":1,"method":"mining.keepalive","params":[]}` + "\n"
	cfg := DefaultConfig(zap.NewNop())
	cfg.MaxFrameBytes = int64(len(line))
	listener := NewListener(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client, conn := NewMockContext(ctx, zap.NewNop(), nil)
	defer conn.Close()
	client.PublicPool = true
	client.MarkAuthorized()
	finished := make(chan error, 1)
	go func() { finished <- spawnClientListener(client, conn, listener) }()
	for range 2 {
		conn.AsyncWriteTestDataToReadBuffer(line)
		conn.ReadTestDataFromBuffer(func(data []byte) {
			var reply JsonRpcResponse
			if err := json.Unmarshal(data, &reply); err != nil || reply.Result != true {
				t.Fatalf("keepalive response: %q, %v", data, err)
			}
		})
	}
	conn.Close()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("listener did not release its frame on close")
	}
	if used := listener.usedFrameBytes.Load(); used != 0 {
		t.Fatalf("closed session retained %d frame bytes", used)
	}
	if !listener.reserveFrameBytes(cfg.MaxFrameBytes) || listener.reserveFrameBytes(1) {
		t.Fatal("shared frame budget did not cap reservations")
	}
}
