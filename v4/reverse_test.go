// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

package tlswrapper

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/hexian000/tlswrapper/v4/mux/h2mux"
)

func TestFindSessionAcceptedIdentity(t *testing.T) {
	s := newTestServer(t, nil)
	t.Cleanup(func() { _ = s.Shutdown() })
	_, accepted := newMuxSessionPair(t, &h2mux.Config{LocalID: "client"}, &h2mux.Config{LocalID: "server"})
	inbound := newTunnel("", s)
	inbound.ss = accepted
	s.acceptedTunnels[accepted] = inbound
	fallback := newTunnel("", s)
	fallback.lastIdentity = "client"
	s.identityTunnels = append(s.identityTunnels, fallback)
	s.mainTunnel = newTunnel("", s)

	if got := s.findSession("client"); got != inbound {
		t.Fatalf("findSession(client) = %p, want active accepted tunnel %p", got, inbound)
	}
	if got := s.findSession("unknown"); got != nil {
		t.Fatalf("findSession(unknown) = %p, want nil", got)
	}
	if got := s.findSession(""); got != s.mainTunnel {
		t.Fatalf("empty identity should still use the main tunnel")
	}
	outboundSession, _ := newMuxSessionPair(t, &h2mux.Config{LocalID: "server"}, &h2mux.Config{LocalID: "client"})
	outbound := newTunnel("configured-peer", s)
	outbound.ss = outboundSession
	s.identityTunnels = append(s.identityTunnels, outbound)
	if got := s.findSession("client"); got != outbound {
		t.Fatalf("active configured outbound tunnel should retain precedence")
	}
	_ = outboundSession.Close()
	if got := s.findSession("client"); got != inbound {
		t.Fatalf("accepted session should precede an inactive outbound fallback")
	}
	_ = accepted.Close()
	if got := s.findSession("client"); got != fallback {
		t.Fatalf("closed accepted session should use the remembered outbound fallback")
	}
	s.identityTunnels = nil
	if got := s.findSession("client"); got != nil {
		t.Fatalf("closed accepted session should not be selected")
	}
}

func TestServerReverseForward(t *testing.T) {
	muxAddr, reverseAddr := freePort(t), freePort(t)
	server := newTestServer(t, map[string]any{
		"mux_listen": muxAddr,
		"identity":   map[string]any{"claim": "server", "listen": map[string]string{"client": reverseAddr}},
	})
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Shutdown() })
	client := newTestServer(t, map[string]any{
		"mux_connect": muxAddr,
		"connect":     startEchoServer(t),
		"identity":    map[string]any{"claim": "client"},
	})
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Shutdown() })
	waitFor(t, 3*time.Second, func() bool { return server.Stats().NumSessions == 1 })
	conn, err := net.DialTimeout("tcp", reverseAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	payload := []byte("reverse stream reaches the client's local service")
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("reverse forwarding: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("reverse payload = %q, want %q", got, payload)
	}
}
