package appapi

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"zeusvpn/internal/core"
	"zeusvpn/internal/tunnel"
)

func TestExternalTunnelUsesProviderProxyWithoutResolvingDestination(t *testing.T) {
	targets := make(chan string, 1)
	server, err := tunnel.ListenMixed("127.0.0.1:0", func(_ context.Context, target string) (net.Conn, error) {
		targets <- target
		client, peer := net.Pipe()
		go func() { defer peer.Close(); io.Copy(peer, peer) }()
		return client, nil
	}, nil, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	addr, dial, err := externalTunnelRoute(&core.State{Status: core.StatusConnected, ProxyAddr: server.Addr()}, 10820)
	if err != nil || addr != server.Addr() || dial == nil {
		t.Fatalf("provider route unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := dial(ctx, "unresolved.example.invalid:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	received := make([]byte, 5)
	if _, err := io.ReadFull(conn, received); err != nil || string(received) != "hello" {
		t.Fatalf("provider stream failed: %v", err)
	}
	if target := <-targets; target != "unresolved.example.invalid:443" {
		t.Fatalf("unexpected target %s", target)
	}
}

func TestExternalTunnelStopsAndRejectsNonLocalProxy(t *testing.T) {
	for _, st := range []*core.State{nil, {Status: core.StatusDisconnected}, {Status: core.StatusConnecting}} {
		addr, dial, err := externalTunnelRoute(st, 10820)
		if addr != "" || dial != nil || err != nil {
			t.Fatal("inactive provider retained a tunnel route")
		}
	}
	for _, addr := range []string{"192.0.2.1:10820", "localhost:10820", "127.0.0.1:0", "127.0.0.1:70000"} {
		if _, dial, err := externalTunnelRoute(&core.State{Status: core.StatusConnected, ProxyAddr: addr}, 10820); err == nil || dial != nil {
			t.Fatalf("invalid provider address accepted: %s", addr)
		}
	}
	addr, dial, err := externalTunnelRoute(&core.State{Status: core.StatusReconnecting}, 10820)
	if err != nil || addr != "127.0.0.1:10820" || dial == nil {
		t.Fatal("reconnecting provider lost its local route")
	}
}
