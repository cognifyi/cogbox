// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
)

type fakeDialer struct {
	mu    sync.Mutex
	calls []string
	peers chan net.Conn
	err   error
}

func newFakeDialer() *fakeDialer {
	return &fakeDialer{peers: make(chan net.Conn, 4)}
}

func (d *fakeDialer) Dial(_ context.Context, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.calls = append(d.calls, addr)
	err := d.err
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}

	proxyEnd, peerEnd := net.Pipe()
	d.peers <- peerEnd
	return proxyEnd, nil
}

func (d *fakeDialer) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.calls)
}

func (d *fakeDialer) lastCall() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.calls) == 0 {
		return ""
	}
	return d.calls[len(d.calls)-1]
}

func startTestProxy(t *testing.T, registry *Registry, dialer Dialer) (*Proxy, string, string) {
	t.Helper()

	proxy := NewProxy(ProxyConfig{
		Registry: registry,
		HTTPPort: 0,
		TLSPort:  0,
		Dialer:   dialer,
	})
	if err := proxy.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = proxy.Close()
	})

	return proxy, localAddr(proxy.httpLn), localAddr(proxy.tlsLn)
}

// localAddr returns the listener's port on 127.0.0.1 so the connection's
// RemoteAddr matches the registry key regardless of the wildcard bind address.
func localAddr(listener net.Listener) string {
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return listener.Addr().String()
	}
	return net.JoinHostPort("127.0.0.1", port)
}

func allowlistRegistry(t *testing.T, sourceIP string, rules ...dto.EgressRuleDTO) *Registry {
	t.Helper()
	registry := NewRegistry()
	registry.Set("sbx", sourceIP, &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: rules})
	return registry
}

func readExactly(t *testing.T, conn net.Conn, n int) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, n)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return buf
}

func waitPeer(t *testing.T, dialer *fakeDialer) net.Conn {
	t.Helper()
	select {
	case peer := <-dialer.peers:
		return peer
	case <-time.After(5 * time.Second):
		t.Fatalf("proxy did not dial upstream (calls=%d)", dialer.callCount())
		return nil
	}
}

func readAll(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	body, err := io.ReadAll(conn)
	if err != nil && !strings.Contains(err.Error(), "connection reset by peer") {
		t.Fatalf("read response: %v", err)
	}
	return body
}

func TestProxyAllowsHTTPHost(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com"})
	dialer := newFakeDialer()
	_, httpAddr, _ := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	request := "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
	if _, err := client.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}

	peer := waitPeer(t, dialer)
	defer peer.Close()

	// The proxy forces one request per connection so a pipelined second Host
	// cannot reach this upstream.
	wantUpstream := "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"
	if got := readExactly(t, peer, len(wantUpstream)); string(got) != wantUpstream {
		t.Fatalf("upstream got %q, want %q", got, wantUpstream)
	}
	if dialer.lastCall() != "example.com:80" {
		t.Fatalf("dialed %q, want example.com:80", dialer.lastCall())
	}

	response := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"
	if _, err := peer.Write([]byte(response)); err != nil {
		t.Fatalf("write response: %v", err)
	}
	if got := readExactly(t, client, len(response)); !bytes.Equal(got, []byte(response)) {
		t.Fatalf("client got %q, want %q", got, response)
	}
}

func TestProxyDropsPipelinedRequest(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com"})
	dialer := newFakeDialer()
	_, httpAddr, _ := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	first := "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
	second := "GET /secret HTTP/1.1\r\nHost: victim.example\r\n\r\n"
	if _, err := client.Write([]byte(first + second)); err != nil {
		t.Fatalf("write request: %v", err)
	}

	peer := waitPeer(t, dialer)
	defer peer.Close()

	wantUpstream := "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"
	if got := readExactly(t, peer, len(wantUpstream)); string(got) != wantUpstream {
		t.Fatalf("upstream got %q, want %q", got, wantUpstream)
	}

	_ = peer.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := peer.Read(make([]byte, 1)); n > 0 || err == nil {
		t.Fatalf("pipelined request reached the upstream (n=%d err=%v)", n, err)
	}

	response := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"
	if _, err := peer.Write([]byte(response)); err != nil {
		t.Fatalf("write response: %v", err)
	}
	if got := readExactly(t, client, len(response)); string(got) != response {
		t.Fatalf("client got %q, want %q", got, response)
	}
}

func TestProxyForwardsHTTPRequestBody(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com"})
	dialer := newFakeDialer()
	_, httpAddr, _ := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	body := "hello=world"
	request := "POST /submit HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\n" + body
	if _, err := client.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}

	peer := waitPeer(t, dialer)
	defer peer.Close()

	wantUpstream := "POST /submit HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\nConnection: close\r\n\r\n" + body
	if got := readExactly(t, peer, len(wantUpstream)); string(got) != wantUpstream {
		t.Fatalf("upstream got %q, want %q", got, wantUpstream)
	}
}

func TestProxyDeniesHTTPHost(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com"})
	dialer := newFakeDialer()
	_, httpAddr, _ := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("GET / HTTP/1.1\r\nHost: evil.example\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}

	body := readAll(t, client)
	const want = "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
	if string(body) != want {
		t.Fatalf("got %q, want %q", body, want)
	}
	if dialer.callCount() != 0 {
		t.Fatalf("denied request must not dial upstream")
	}
}

func TestProxyDeniesMissingPolicy(t *testing.T) {
	dialer := newFakeDialer()
	_, httpAddr, _ := startTestProxy(t, NewRegistry(), dialer.Dial)

	client, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}

	body := readAll(t, client)
	if !strings.HasPrefix(string(body), "HTTP/1.1 403 Forbidden") {
		t.Fatalf("got %q, want 403", body)
	}
	if dialer.callCount() != 0 {
		t.Fatalf("missing policy must not dial upstream")
	}
}

func TestProxyAllowsTLSClientHello(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}})
	dialer := newFakeDialer()
	_, _, tlsAddr := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", tlsAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	hello := buildClientHello("example.com")
	if _, err := client.Write(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	peer := waitPeer(t, dialer)
	defer peer.Close()

	if got := readExactly(t, peer, len(hello)); !bytes.Equal(got, hello) {
		t.Fatalf("upstream did not receive the exact ClientHello")
	}
	if dialer.lastCall() != "example.com:443" {
		t.Fatalf("dialed %q, want example.com:443", dialer.lastCall())
	}

	response := []byte{0x16, 0x03, 0x03, 0x00, 0x02, 0x0a, 0x0b}
	if _, err := peer.Write(response); err != nil {
		t.Fatalf("write response: %v", err)
	}
	if got := readExactly(t, client, len(response)); !bytes.Equal(got, response) {
		t.Fatalf("client got %v, want %v", got, response)
	}
}

func TestProxyAllowsSplitClientHello(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}})
	dialer := newFakeDialer()
	_, _, tlsAddr := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", tlsAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	hello := splitClientHello(buildClientHello("example.com"), 10)
	if _, err := client.Write(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	peer := waitPeer(t, dialer)
	defer peer.Close()

	if got := readExactly(t, peer, len(hello)); !bytes.Equal(got, hello) {
		t.Fatalf("upstream did not receive the exact split ClientHello")
	}
	if dialer.lastCall() != "example.com:443" {
		t.Fatalf("dialed %q, want example.com:443", dialer.lastCall())
	}

	response := []byte{0x16, 0x03, 0x03, 0x00, 0x02, 0x0a, 0x0b}
	if _, err := peer.Write(response); err != nil {
		t.Fatalf("write response: %v", err)
	}
	if got := readExactly(t, client, len(response)); !bytes.Equal(got, response) {
		t.Fatalf("client got %v, want %v", got, response)
	}
}

func TestProxyDeniesTLSWithoutSNI(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomainSuffix, Pattern: "example.com", Ports: []int{443}})
	dialer := newFakeDialer()
	_, _, tlsAddr := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", tlsAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	if _, err := client.Write(buildClientHello("")); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	body := readAll(t, client)
	if len(body) != 0 {
		t.Fatalf("expected connection to be closed without data, got %v", body)
	}
	if dialer.callCount() != 0 {
		t.Fatalf("TLS without SNI must not dial upstream")
	}
}

func TestProxyDeniesTLSUnknownSNI(t *testing.T) {
	registry := allowlistRegistry(t, "127.0.0.1", dto.EgressRuleDTO{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}})
	dialer := newFakeDialer()
	_, _, tlsAddr := startTestProxy(t, registry, dialer.Dial)

	client, err := net.Dial("tcp", tlsAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer client.Close()

	if _, err := client.Write(buildClientHello("evil.example")); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	body := readAll(t, client)
	if len(body) != 0 {
		t.Fatalf("expected connection to be closed without data, got %v", body)
	}
	if dialer.callCount() != 0 {
		t.Fatalf("denied SNI must not dial upstream")
	}
}

func TestHostAllowed(t *testing.T) {
	allowAllPorts := func(pattern string) *dto.EgressPolicyDTO {
		return &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{{Kind: KindDomain, Pattern: pattern}}}
	}
	suffix := func(pattern string, ports ...int) *dto.EgressPolicyDTO {
		return &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{{Kind: KindDomainSuffix, Pattern: pattern, Ports: ports}}}
	}

	tests := []struct {
		name   string
		policy *dto.EgressPolicyDTO
		host   string
		port   int
		want   bool
	}{
		{name: "nil policy", policy: nil, host: "example.com", port: 80},
		{name: "deny mode", policy: &dto.EgressPolicyDTO{Mode: ModeDeny}, host: "example.com", port: 80},
		{name: "exact domain", policy: allowAllPorts("example.com"), host: "example.com", port: 80, want: true},
		{name: "exact domain subdomain no", policy: allowAllPorts("example.com"), host: "www.example.com", port: 80},
		{name: "case insensitive", policy: allowAllPorts("Example.COM"), host: "example.com", port: 80, want: true},
		{name: "wildcard pattern exact", policy: allowAllPorts("*.example.com"), host: "example.com", port: 80, want: true},
		{name: "wildcard pattern subdomain", policy: allowAllPorts("*.example.com"), host: "api.example.com", port: 80, want: true},
		{name: "wildcard pattern not a boundary", policy: allowAllPorts("*.example.com"), host: "badexample.com", port: 80},
		{name: "suffix equal", policy: suffix("example.com"), host: "example.com", port: 443, want: true},
		{name: "suffix subdomain", policy: suffix("example.com"), host: "api.example.com", port: 443, want: true},
		{name: "suffix not a boundary", policy: suffix("example.com"), host: "badexample.com", port: 443},
		{name: "suffix deeper", policy: suffix("example.com"), host: "a.b.example.com", port: 443, want: true},
		{name: "port mismatch", policy: suffix("example.com", 443), host: "example.com", port: 80},
		{name: "port match", policy: suffix("example.com", 80, 443), host: "example.com", port: 443, want: true},
		{name: "unknown kind", policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{{Kind: KindCIDR, Pattern: "10.0.0.0/8"}}}, host: "example.com", port: 80},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hostAllowed(tt.policy, tt.host, tt.port); got != tt.want {
				t.Fatalf("hostAllowed(%q, %d) = %v, want %v", tt.host, tt.port, got, tt.want)
			}
		})
	}
}

func TestNormalizeHost(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Example.COM.", "example.com"},
		{"example.com:443", "example.com"},
		{"[2001:db8::1]:443", "2001:db8::1"},
		{"  example.com  ", "example.com"},
	}
	for _, tt := range tests {
		if got := normalizeHost(tt.in); got != tt.want {
			t.Fatalf("normalizeHost(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestHTTPRequestHost(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    string
		wantErr bool
	}{
		{name: "host header", payload: "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", want: "example.com"},
		{name: "host header with port", payload: "GET / HTTP/1.1\r\nhost: example.com:8080\r\n\r\n", want: "example.com:8080"},
		{name: "absolute form wins", payload: "GET http://example.com/path HTTP/1.1\r\nHost: other.example\r\n\r\n", want: "example.com"},
		{name: "missing host", payload: "GET / HTTP/1.1\r\n\r\n", wantErr: true},
		{name: "malformed request line", payload: "nonsense\r\n\r\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := httpRequestHost([]byte(tt.payload))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got host %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClientHelloSNI(t *testing.T) {
	hello := buildClientHello("example.com")

	withoutSNI := buildClientHello("")

	wrongType := append([]byte(nil), hello...)
	wrongType[0] = 0x17

	truncated := append([]byte(nil), hello[:len(hello)-3]...)

	noExtensions := append([]byte(nil), withoutSNI...)

	tests := []struct {
		name    string
		payload []byte
		want    string
		wantErr bool
	}{
		{name: "valid", payload: hello, want: "example.com"},
		{name: "split records", payload: splitClientHello(hello, 10), want: "example.com"},
		{name: "no sni", payload: withoutSNI, wantErr: true},
		{name: "wrong content type", payload: wrongType, wantErr: true},
		{name: "truncated record", payload: truncated, wantErr: true},
		{name: "empty extensions", payload: noExtensions, wantErr: true},
		{name: "empty payload", payload: nil, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := clientHelloSNI(tt.payload)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got sni %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// splitClientHello rewraps a single-record ClientHello as two TLS records with
// the handshake message split at the given offset.
func splitClientHello(hello []byte, at int) []byte {
	handshake := hello[5:]
	parts := [][]byte{handshake[:at], handshake[at:]}

	var out []byte
	for _, part := range parts {
		record := make([]byte, 5+len(part))
		record[0] = 0x16
		record[1] = 0x03
		record[2] = 0x03
		binary.BigEndian.PutUint16(record[3:5], uint16(len(part)))
		copy(record[5:], part)
		out = append(out, record...)
	}
	return out
}

// buildClientHello assembles a single TLS record containing a ClientHello with
// an optional server_name extension.
func buildClientHello(sni string) []byte {
	var extensions []byte
	if sni != "" {
		name := []byte(sni)
		serverNameList := make([]byte, 0, 3+len(name))
		serverNameList = append(serverNameList, 0)
		serverNameList = append(serverNameList, byte(len(name)>>8), byte(len(name)))
		serverNameList = append(serverNameList, name...)

		// extension_data is a length-prefixed ServerNameList.
		ext := make([]byte, 6+len(serverNameList))
		binary.BigEndian.PutUint16(ext[0:2], 0) // server_name
		binary.BigEndian.PutUint16(ext[2:4], uint16(2+len(serverNameList)))
		binary.BigEndian.PutUint16(ext[4:6], uint16(len(serverNameList)))
		copy(ext[6:], serverNameList)
		extensions = append(extensions, ext...)
	}

	var body []byte
	body = append(body, 0x03, 0x03)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0x00)
	body = append(body, 0x00, 0x02, 0x13, 0x01)
	body = append(body, 0x01, 0x00)
	body = append(body, byte(len(extensions)>>8), byte(len(extensions)))
	body = append(body, extensions...)

	handshake := make([]byte, 4+len(body))
	handshake[0] = 0x01
	handshake[1] = byte(len(body) >> 16)
	handshake[2] = byte(len(body) >> 8)
	handshake[3] = byte(len(body))
	copy(handshake[4:], body)

	record := make([]byte, 5+len(handshake))
	record[0] = 0x16
	record[1] = 0x03
	record[2] = 0x01
	binary.BigEndian.PutUint16(record[3:5], uint16(len(handshake)))
	copy(record[5:], handshake)
	return record
}
