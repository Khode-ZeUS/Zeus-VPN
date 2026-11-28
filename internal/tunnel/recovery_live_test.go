//go:build e2e

package tunnel

import (
	"context"
	"testing"
	"time"
	"zeusvpn/internal/netx"
	"zeusvpn/internal/store"
)

// This live check sends no account token and changes no system settings.
func TestPublicUpstreamViaOwnWorker(t *testing.T) {
	relay, err := netx.NewManagedRelay(store.ManagedRelayURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	up, err := NewRelayedUpstream(ctx, "p.m1.fastly-masque.net", 2499, "", nil, relay)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	if err := up.Warmup(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := up.Dial(ctx, "example.com:443")
	if conn != nil {
		conn.Close()
	}
	t.Logf("own Worker CONNECT: %v", err)
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if err != nil {
		if _, ok := err.(*RefusedError); !ok {
			t.Fatal(err)
		}
	}
}
