package appapi

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"zeusvpn/internal/core"
	"zeusvpn/internal/netx"
)

// The iOS UI and PacketTunnel provider are different processes. The provider's
// loopback SOCKS listener carries sign-in through the same established VPN.
// Constructing this route does not open a socket or block the native UI thread.
func externalTunnelRoute(st *core.State, fallbackPort int) (string, func(context.Context, string) (net.Conn, error), error) {
	if st == nil || (st.Status != core.StatusConnected && st.Status != core.StatusReconnecting) {
		return "", nil, nil
	}
	addr := st.ProxyAddr
	if addr == "" {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(fallbackPort))
	}
	host, port, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	n, portErr := strconv.Atoi(port)
	if err != nil || ip == nil || !ip.IsLoopback() || portErr != nil || n < 1 || n > 65535 {
		return "", nil, fmt.Errorf("the VPN extension reported an invalid local proxy")
	}
	dial, err := netx.UpstreamDialer("socks5://" + addr)
	if err != nil {
		return "", nil, err
	}
	return addr, func(ctx context.Context, target string) (net.Conn, error) {
		return dial(ctx, "tcp", target)
	}, nil
}
