package tunnel

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestAddressRaceClosesSocketOnCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	closed := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = io.Copy(io.Discard, conn)
		closed <- err
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	up := &Upstream{}
	ep := endpoint{host: "example.invalid", port: port,
		addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := up.connectTLS(ctx, ep, "h2"); err == nil {
		t.Fatal("stalled TLS unexpectedly succeeded")
	}
	if time.Since(started) > time.Second {
		t.Fatal("cancellation did not stop address attempts")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("abandoned socket remained open: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("abandoned socket was not closed")
	}
}
