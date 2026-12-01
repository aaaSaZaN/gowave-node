package xray

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/aaaSaZaN/gowave-node/internal/config"
)

const (
	activeCoreConfig    = "/config"
	candidateCoreConfig = "/validate"
)

type configSocket struct {
	address string
	server  *http.Server

	mu        sync.RWMutex
	active    []byte
	candidate []byte
}

func newConfigSocket() (*configSocket, error) {
	name, err := config.RandomToken()
	if err != nil {
		return nil, err
	}
	address := "@gowave-xray-" + name[:24]
	listener, err := net.Listen("unix", address)
	if err != nil {
		return nil, fmt.Errorf("listen for Xray configuration: %w", err)
	}
	source := &configSocket{address: address}
	source.server = &http.Server{
		Handler:           source,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      15 * time.Second,
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, configSocketPeer{}, configSocketPeerAllowed(conn))
		},
	}
	go func() {
		if err := source.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[XRAY] Configuration socket: %v", err)
		}
	}()
	return source, nil
}

type configSocketPeer struct{}

// Abstract sockets have no filesystem permissions. Authenticate the connecting
// process without putting a token in the core's command line or startup logs.
func configSocketPeerAllowed(conn net.Conn) bool {
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return false
	}
	var cred *syscall.Ucred
	var credErr error
	err = raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	return err == nil && credErr == nil && cred != nil && cred.Uid == uint32(os.Geteuid())
}

func (s *configSocket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if allowed, _ := r.Context().Value(configSocketPeer{}).(bool); !allowed {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.mu.RLock()
	var data []byte
	switch r.URL.Path {
	case activeCoreConfig:
		data = s.active
	case candidateCoreConfig:
		data = s.candidate
	}
	s.mu.RUnlock()
	if data == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (s *configSocket) setActive(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = data
}

func (s *configSocket) setCandidate(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.candidate = data
}

func (s *configSocket) close() error {
	return s.server.Close()
}
