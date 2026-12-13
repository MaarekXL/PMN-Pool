package gostratum

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"
)

type DisconnectChannel chan *StratumContext
type StateGenerator func() any
type EventHandler func(ctx *StratumContext, event JsonRpcEvent) error

type StratumClientListener interface {
	OnConnect(ctx *StratumContext)
	OnDisconnect(ctx *StratumContext)
}

type StratumHandlerMap map[string]EventHandler

type StratumStats struct {
	Disconnects int64
}

type StratumListenerConfig struct {
	Logger              *zap.Logger
	HandlerMap          StratumHandlerMap
	ClientListener      StratumClientListener
	StateGenerator      StateGenerator
	Port                string
	TLSConfig           *tls.Config
	MaxConnections      int
	MaxConnectionsPerIP int
	IdleTimeout         time.Duration
	MaxFrameBytes       int64
}

type StratumListener struct {
	StratumListenerConfig
	disconnectChannel DisconnectChannel
	stats             StratumStats
	workerGroup       sync.WaitGroup
	connectionSlots   chan struct{}
	peerMu            sync.Mutex
	peers             map[netip.Prefix]int
	usedFrameBytes    atomic.Int64
}

func NewListener(cfg StratumListenerConfig) *StratumListener {
	listener := &StratumListener{
		StratumListenerConfig: cfg,
		workerGroup:           sync.WaitGroup{},
		disconnectChannel:     make(DisconnectChannel),
	}

	listener.Logger = listener.Logger.With(
		zap.String("component", "stratum"),
		zap.String("address", listener.Port),
	)
	if cfg.MaxConnections <= 0 {
		cfg.MaxConnections = 128
	}
	listener.connectionSlots = make(chan struct{}, cfg.MaxConnections)
	listener.peers = make(map[netip.Prefix]int)

	if listener.StateGenerator == nil {
		listener.Logger.Warn("no state generator provided, using default")
		listener.StateGenerator = func() any { return nil }
	}

	return listener
}

func (s *StratumListener) Listen(ctx context.Context) error {
	serverContext, cancel := context.WithCancel(ctx)
	defer cancel()

	lc := net.ListenConfig{}
	server, err := lc.Listen(ctx, "tcp", s.Port)
	if err != nil {
		return errors.Wrapf(err, "failed listening to socket %s", s.Port)
	}
	defer server.Close()
	if s.TLSConfig != nil {
		server = tls.NewListener(server, s.TLSConfig)
	}

	s.workerGroup.Add(2)
	go s.disconnectListener(serverContext)
	go s.tcpListener(serverContext, server)

	// block here until the context is killed
	<-ctx.Done() // context cancelled, so kill the server
	cancel()
	server.Close()
	s.workerGroup.Wait()
	return context.Canceled
}

func remoteHost(connection net.Conn) string {
	address := connection.RemoteAddr().String()
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return address
}

func (s *StratumListener) reservePeer(host string) (func(), bool) {
	if s.MaxConnectionsPerIP <= 0 {
		return func() {}, true
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return nil, false
	}
	address = address.Unmap().WithZone("")
	bits := 64
	if address.Is4() {
		bits = 32
	}
	prefix := netip.PrefixFrom(address, bits).Masked()
	s.peerMu.Lock()
	defer s.peerMu.Unlock()
	if s.peers[prefix] >= s.MaxConnectionsPerIP {
		return nil, false
	}
	s.peers[prefix]++
	return func() {
		s.peerMu.Lock()
		defer s.peerMu.Unlock()
		s.peers[prefix]--
		if s.peers[prefix] == 0 {
			delete(s.peers, prefix)
		}
	}, true
}

func (s *StratumListener) newClient(ctx context.Context, connection net.Conn) {
	addr := remoteHost(connection)
	releasePeer, ok := s.reservePeer(addr)
	if !ok {
		connection.Close()
		<-s.connectionSlots
		return
	}
	_, secure := connection.(*tls.Conn)
	clientContext := &StratumContext{
		parentContext: ctx,
		RemoteAddr:    addr,
		Logger:        s.Logger.With(zap.String("client", addr)),
		connection:    connection,
		State:         s.StateGenerator(),
		onDisconnect:  s.disconnectChannel,
		Secure:        secure,
		done:          make(chan struct{}),
	}

	s.Logger.Info(fmt.Sprintf("new client connecting - %s", addr))

	if s.ClientListener != nil { // TODO: should this be before we spawn the handler?
		s.ClientListener.OnConnect(clientContext)
	}

	s.workerGroup.Add(1)
	go func() {
		defer s.workerGroup.Done()
		defer func() { <-s.connectionSlots }()
		defer releasePeer()
		spawnClientListener(clientContext, connection, s)
	}()

}

func (s *StratumListener) HandleEvent(ctx *StratumContext, event JsonRpcEvent) error {
	if handler, exists := s.HandlerMap[string(event.Method)]; exists {
		return handler(ctx, event)
	}
	//s.Logger.Warn(fmt.Sprintf("unhandled event '%+v'", event))
	return nil
}

func (s *StratumListener) disconnectListener(ctx context.Context) {
	defer s.workerGroup.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case client := <-s.disconnectChannel:
			s.Logger.Info(fmt.Sprintf("client disconnecting - %s", client.RemoteAddr))
			s.stats.Disconnects++
			if s.ClientListener != nil {
				s.ClientListener.OnDisconnect(client)
			}
		}
	}
}

func (s *StratumListener) tcpListener(ctx context.Context, server net.Listener) {
	defer s.workerGroup.Done()
	for { // listen and spin forever
		connection, err := server.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.Logger.Error("failed to accept incoming connection", zap.Error(err))
			continue
		}
		select {
		case s.connectionSlots <- struct{}{}:
		default:
			connection.Close()
			continue
		}
		s.newClient(ctx, connection)
	}
}

func (s *StratumListener) reserveFrameBytes(size int64) bool {
	for {
		used := s.usedFrameBytes.Load()
		if size > s.MaxFrameBytes-used {
			return false
		}
		if s.usedFrameBytes.CompareAndSwap(used, used+size) {
			return true
		}
	}
}
