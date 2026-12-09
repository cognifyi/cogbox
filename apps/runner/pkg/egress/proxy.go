// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
)

const (
	// proxyReadTimeout bounds how long a client may take to send the request
	// prefix (HTTP headers / TLS ClientHello).
	proxyReadTimeout = 15 * time.Second
	// proxyMaxPrefixSize bounds both the HTTP header block and a TLS record.
	proxyMaxPrefixSize = 16 * 1024
	// proxyMaxTLSHandshakeSize bounds a ClientHello fragmented across records.
	proxyMaxTLSHandshakeSize = 64 * 1024
	proxyDialTimeout         = 10 * time.Second
)

// Dialer dials the upstream host. It is injectable so the proxy can be tested
// with net.Pipe.
type Dialer func(ctx context.Context, addr string) (net.Conn, error)

type ProxyConfig struct {
	Logger   *slog.Logger
	Registry *Registry
	HTTPPort int
	TLSPort  int
	Dialer   Dialer
}

type proxyProtocol int

const (
	protocolHTTP proxyProtocol = iota
	protocolTLS
)

// Proxy is a transparent egress proxy. iptables redirects sandbox TCP 80/443
// here; the proxy resolves the sandbox policy by source IP and allows or denies
// based on the HTTP Host header / TLS SNI.
type Proxy struct {
	logger   *slog.Logger
	registry *Registry
	httpPort int
	tlsPort  int
	dialer   Dialer

	ctx    context.Context
	cancel context.CancelFunc
	httpLn net.Listener
	tlsLn  net.Listener

	connMu sync.Mutex
	conns  map[net.Conn]struct{}

	closeOnce sync.Once
}

func NewProxy(cfg ProxyConfig) *Proxy {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	registry := cfg.Registry
	if registry == nil {
		registry = NewRegistry()
	}
	dialer := cfg.Dialer
	if dialer == nil {
		dialer = defaultDialer
	}
	return &Proxy{
		logger:   logger.With(slog.String("component", "egress_proxy")),
		registry: registry,
		httpPort: cfg.HTTPPort,
		tlsPort:  cfg.TLSPort,
		dialer:   dialer,
		conns:    make(map[net.Conn]struct{}),
	}
}

// Start binds the HTTP and TLS listeners and serves them until Close.
func (p *Proxy) Start(ctx context.Context) error {
	httpLn, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", p.httpPort))
	if err != nil {
		return fmt.Errorf("listen egress proxy http port %d: %w", p.httpPort, err)
	}

	tlsLn, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", p.tlsPort))
	if err != nil {
		_ = httpLn.Close()
		return fmt.Errorf("listen egress proxy tls port %d: %w", p.tlsPort, err)
	}

	p.ctx, p.cancel = context.WithCancel(ctx)
	p.httpLn, p.tlsLn = httpLn, tlsLn

	go p.serve(httpLn, protocolHTTP)
	go p.serve(tlsLn, protocolTLS)
	p.logger.Info("Egress proxy started", "httpPort", p.httpPort, "tlsPort", p.tlsPort)
	return nil
}

// Close stops the listeners and closes any in-flight connections.
func (p *Proxy) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		if p.cancel != nil {
			p.cancel()
		}
		if p.httpLn != nil {
			if err := p.httpLn.Close(); err != nil {
				closeErr = err
			}
		}
		if p.tlsLn != nil {
			if err := p.tlsLn.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}

		p.connMu.Lock()
		for conn := range p.conns {
			_ = conn.Close()
		}
		p.connMu.Unlock()
	})
	return closeErr
}

func (p *Proxy) serve(listener net.Listener, protocol proxyProtocol) {
	const minBackoff = 5 * time.Millisecond
	const maxBackoff = time.Second

	backoff := minBackoff
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || p.ctx.Err() != nil {
				return
			}
			// A transient accept failure (file descriptor pressure, connection
			// aborted before accept) must not stop the listener: the filter chain
			// keeps redirecting traffic, so giving up would drop every request.
			p.logger.Warn("Egress proxy accept failed, retrying", "error", err, "retryIn", backoff)
			timer := time.NewTimer(backoff)
			select {
			case <-p.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}
		backoff = minBackoff
		p.track(conn)
		go func() {
			defer p.untrack(conn)
			p.handle(conn, protocol)
		}()
	}
}

func (p *Proxy) track(conn net.Conn) {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	p.conns[conn] = struct{}{}
}

func (p *Proxy) untrack(conn net.Conn) {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	delete(p.conns, conn)
}

func (p *Proxy) handle(client net.Conn, protocol proxyProtocol) {
	defer client.Close()

	sourceIP := remoteIP(client)
	targetPort := 80
	if protocol == protocolTLS {
		targetPort = 443
	}

	policy, ok := p.registry.Lookup(sourceIP)
	if !ok || policy == nil || policy.Mode != ModeAllowlist {
		p.logger.Info("Egress proxy denied connection", "sourceIp", sourceIP, "port", targetPort, "reason", "no allowlist policy")
		p.deny(client, protocol)
		return
	}

	var payload []byte
	var host string
	var err error
	if protocol == protocolTLS {
		payload, err = readTLSClientHello(client)
		if err == nil {
			host, err = clientHelloSNI(payload)
		}
	} else {
		payload, err = readHTTPRequest(client)
		if err == nil {
			host, err = httpRequestHost(payload)
		}
	}
	if err != nil || host == "" {
		p.logger.Info("Egress proxy denied request", "sourceIp", sourceIP, "port", targetPort, "error", err)
		p.deny(client, protocol)
		return
	}

	host = normalizeHost(host)
	if !hostAllowed(policy, host, targetPort) {
		p.logger.Info("Egress proxy denied host", "sourceIp", sourceIP, "host", host, "port", targetPort)
		p.deny(client, protocol)
		return
	}

	// The prefix has been read; the tunnel itself must not inherit the short
	// request-read deadline.
	_ = client.SetReadDeadline(time.Time{})

	if protocol == protocolHTTP {
		p.relayHTTP(client, payload, host, targetPort, sourceIP)
		return
	}

	upstream, err := p.dialer(p.ctx, net.JoinHostPort(host, strconv.Itoa(targetPort)))
	if err != nil {
		p.logger.Info("Egress proxy upstream dial failed", "sourceIp", sourceIP, "host", host, "port", targetPort, "error", err)
		p.deny(client, protocol)
		return
	}
	p.track(upstream)
	defer func() {
		p.untrack(upstream)
		_ = upstream.Close()
	}()

	if _, err := upstream.Write(payload); err != nil {
		return
	}
	p.splice(upstream, client)
}

// relayHTTP forwards exactly one HTTP request and then relays the response.
//
// The connection is deliberately not spliced: after the first request, a
// pipelined request with a different Host would otherwise reach the upstream
// chosen for the allowed Host, and a shared IP (S3, CDN) would serve the
// disallowed virtual host. Reading only the declared body and forcing
// "Connection: close" keeps the allowlist decision tied to the request that was
// actually checked.
func (p *Proxy) relayHTTP(client net.Conn, payload []byte, host string, port int, sourceIP string) {
	headerEnd := bytes.Index(payload, []byte("\r\n\r\n"))
	if headerEnd < 0 {
		p.logger.Info("Egress proxy denied malformed HTTP request", "sourceIp", sourceIP, "host", host)
		p.deny(client, protocolHTTP)
		return
	}
	headerEnd += 4

	framing, err := readHTTPFraming(payload[:headerEnd])
	if err != nil {
		p.logger.Info("Egress proxy denied HTTP body", "sourceIp", sourceIP, "host", host, "error", err)
		p.deny(client, protocolHTTP)
		return
	}

	upstream, err := p.dialer(p.ctx, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		p.logger.Info("Egress proxy upstream dial failed", "sourceIp", sourceIP, "host", host, "port", port, "error", err)
		p.deny(client, protocolHTTP)
		return
	}
	p.track(upstream)
	defer func() {
		p.untrack(upstream)
		_ = upstream.Close()
	}()

	if _, err := upstream.Write(forceConnectionClose(payload[:headerEnd])); err != nil {
		return
	}
	if err := forwardHTTPBody(upstream, client, payload[headerEnd:], framing); err != nil {
		return
	}
	if closer, ok := upstream.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
	}

	_, _ = io.Copy(client, upstream)
	if closer, ok := client.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
	}
}

type httpFraming struct {
	length  int64
	chunked bool
}

// readHTTPFraming reads the request body framing from a complete header block.
func readHTTPFraming(header []byte) (httpFraming, error) {
	var framing httpFraming
	lines := strings.Split(string(header), "\r\n")
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "transfer-encoding":
			if strings.Contains(strings.ToLower(value), "chunked") {
				framing.chunked = true
			}
		case "content-length":
			length, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || length < 0 {
				return framing, fmt.Errorf("invalid Content-Length %q", value)
			}
			framing.length = length
		}
	}
	if framing.chunked && framing.length > 0 {
		return framing, errors.New("request has both Transfer-Encoding and Content-Length")
	}
	return framing, nil
}

// forwardHTTPBody writes the request body as declared by its framing. Bytes the
// client sent beyond that body (a pipelined second request) are dropped.
func forwardHTTPBody(dst io.Writer, src io.Reader, buffered []byte, framing httpFraming) error {
	reader := io.MultiReader(bytes.NewReader(buffered), src)
	if framing.chunked {
		return copyChunkedBody(dst, bufio.NewReader(reader))
	}
	if framing.length > 0 {
		if _, err := io.CopyN(dst, reader, framing.length); err != nil {
			return err
		}
	}
	return nil
}

func copyChunkedBody(dst io.Writer, reader *bufio.Reader) error {
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		sizeField := strings.TrimSuffix(line, "\r\n")
		if semicolon := strings.IndexByte(sizeField, ';'); semicolon >= 0 {
			sizeField = sizeField[:semicolon]
		}
		size, err := strconv.ParseInt(strings.TrimSpace(sizeField), 16, 64)
		if err != nil || size < 0 {
			return fmt.Errorf("invalid chunk size %q", line)
		}
		if size == 0 {
			for {
				trailer, err := reader.ReadString('\n')
				if err != nil {
					return err
				}
				if trailer == "\r\n" {
					return nil
				}
			}
		}
		// chunk-data followed by CRLF
		if _, err := io.CopyN(dst, reader, size+2); err != nil {
			return err
		}
	}
}

// forceConnectionClose rewrites the header block so the upstream answers this
// one request and closes, which terminates the response relay.
func forceConnectionClose(header []byte) []byte {
	block := strings.TrimSuffix(string(header), "\r\n\r\n")
	lines := strings.Split(block, "\r\n")
	out := make([]string, 0, len(lines)+1)
	for i, line := range lines {
		if i > 0 {
			if name, _, ok := strings.Cut(line, ":"); ok {
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "connection", "proxy-connection", "keep-alive":
					continue
				}
			}
		}
		out = append(out, line)
	}
	out = append(out, "Connection: close")
	return []byte(strings.Join(out, "\r\n") + "\r\n\r\n")
}

func (p *Proxy) deny(conn net.Conn, protocol proxyProtocol) {
	if protocol == protocolHTTP {
		_, _ = conn.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
	}
	_ = conn.Close()
}

// splice copies bytes in both directions and half-closes the destination when
// one side ends, so the peer still receives everything already sent.
func (p *Proxy) splice(upstream, client net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyAndHalfClose(upstream, client)
	}()
	go func() {
		defer wg.Done()
		copyAndHalfClose(client, upstream)
	}()
	wg.Wait()
}

func copyAndHalfClose(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	if closer, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
		return
	}
	_ = dst.Close()
}

func defaultDialer(ctx context.Context, addr string) (net.Conn, error) {
	dialer := net.Dialer{
		Timeout: proxyDialTimeout,
		// An allowlisted hostname is dialed from the runner, so its A record
		// could point at the node's metadata service, another sandbox on the
		// Docker bridge, or any other local socket. The sandbox cannot reach
		// those directly, and the proxy must not hand them a relay: private
		// destinations are reachable only through an explicit cidr rule, which
		// bypasses the proxy.
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("refusing to dial unresolved address %q", address)
			}
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsPrivate() {
				return fmt.Errorf("refusing to dial non-routable address %s", host)
			}
			return nil
		},
	}
	return dialer.DialContext(ctx, "tcp", addr)
}

func remoteIP(conn net.Conn) string {
	addr := conn.RemoteAddr().String()
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// readTLSClientHello reads the TLS records carrying the ClientHello. A modern
// client (or a post-quantum key share) can split the handshake message across
// several records, so records are accumulated until the handshake length is
// satisfied.
func readTLSClientHello(conn net.Conn) ([]byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(proxyReadTimeout))

	var payload []byte
	for {
		header := make([]byte, 5)
		if _, err := io.ReadFull(conn, header); err != nil {
			return payload, err
		}
		if header[0] != 0x16 {
			if len(payload) == 0 {
				return header, errors.New("not a TLS handshake record")
			}
			return payload, errors.New("unexpected TLS record inside ClientHello")
		}

		recordLen := int(binary.BigEndian.Uint16(header[3:5]))
		if recordLen <= 0 || recordLen > proxyMaxPrefixSize {
			return header, fmt.Errorf("invalid TLS record length %d", recordLen)
		}

		body := make([]byte, recordLen)
		if _, err := io.ReadFull(conn, body); err != nil {
			return payload, err
		}

		payload = append(payload, header...)
		payload = append(payload, body...)
		if len(payload) > proxyMaxTLSHandshakeSize {
			return payload, errors.New("ClientHello too large")
		}
		if _, err := tlsHandshakeBytes(payload); err == nil {
			return payload, nil
		}
	}
}

// tlsHandshakeBytes concatenates the handshake-message fragments carried by a
// run of handshake records and returns the complete ClientHello message.
func tlsHandshakeBytes(payload []byte) ([]byte, error) {
	var handshake []byte
	rest := payload
	for {
		if len(rest) < 5 {
			return nil, errors.New("truncated TLS record header")
		}
		if rest[0] != 0x16 {
			return nil, errors.New("not a TLS handshake record")
		}
		recordLen := int(binary.BigEndian.Uint16(rest[3:5]))
		if len(rest) < 5+recordLen {
			return nil, errors.New("truncated TLS record")
		}
		handshake = append(handshake, rest[5:5+recordLen]...)
		rest = rest[5+recordLen:]

		if len(handshake) >= 4 {
			handshakeLen := int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3])
			if len(handshake) >= 4+handshakeLen {
				return handshake[:4+handshakeLen], nil
			}
			if len(rest) == 0 {
				return nil, errors.New("truncated ClientHello")
			}
			continue
		}
		if len(rest) == 0 {
			return nil, errors.New("truncated TLS handshake")
		}
	}
}

// readHTTPRequest reads until the end of the header block.
func readHTTPRequest(conn net.Conn) ([]byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(proxyReadTimeout))

	buf := make([]byte, 0, 512)
	tmp := make([]byte, 4096)
	for len(buf) < proxyMaxPrefixSize {
		n, err := conn.Read(tmp)
		if n > 0 {
			room := proxyMaxPrefixSize - len(buf)
			if n > room {
				n = room
			}
			buf = append(buf, tmp[:n]...)
			if bytes.Contains(buf, []byte("\r\n\r\n")) {
				return buf, nil
			}
		}
		if err != nil {
			return buf, err
		}
	}
	return buf, errors.New("HTTP header too large")
}

// httpRequestHost extracts the host from the absolute-form request target or
// the Host header.
func httpRequestHost(payload []byte) (string, error) {
	lines := strings.Split(string(payload), "\r\n")
	if len(lines) == 0 {
		return "", errors.New("empty HTTP request")
	}

	fields := strings.Fields(lines[0])
	if len(fields) < 2 {
		return "", errors.New("malformed HTTP request line")
	}

	if parsed, err := url.Parse(fields[1]); err == nil && parsed.IsAbs() && parsed.Host != "" {
		return parsed.Hostname(), nil
	}

	for _, line := range lines[1:] {
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(name), "Host") {
			return strings.TrimSpace(value), nil
		}
	}

	return "", errors.New("HTTP request has no host")
}

// clientHelloSNI extracts the server_name extension from a ClientHello that may
// span several TLS records.
func clientHelloSNI(payload []byte) (string, error) {
	handshake, err := tlsHandshakeBytes(payload)
	if err != nil {
		return "", err
	}
	if handshake[0] != 0x01 {
		return "", fmt.Errorf("unexpected TLS handshake type %d", handshake[0])
	}

	body := handshake[4:]
	// client_version (2) + random (32)
	if len(body) < 2+32 {
		return "", errors.New("truncated ClientHello")
	}
	body = body[2+32:]

	// session_id
	if len(body) < 1 {
		return "", errors.New("truncated ClientHello")
	}
	sessionIDLen := int(body[0])
	body = body[1:]
	if len(body) < sessionIDLen {
		return "", errors.New("truncated ClientHello session id")
	}
	body = body[sessionIDLen:]

	// cipher_suites
	if len(body) < 2 {
		return "", errors.New("truncated ClientHello cipher suites")
	}
	cipherSuitesLen := int(binary.BigEndian.Uint16(body[:2]))
	body = body[2:]
	if len(body) < cipherSuitesLen {
		return "", errors.New("truncated ClientHello cipher suites")
	}
	body = body[cipherSuitesLen:]

	// compression_methods
	if len(body) < 1 {
		return "", errors.New("truncated ClientHello compression methods")
	}
	compressionLen := int(body[0])
	body = body[1:]
	if len(body) < compressionLen {
		return "", errors.New("truncated ClientHello compression methods")
	}
	body = body[compressionLen:]

	if len(body) == 0 {
		return "", errors.New("ClientHello has no extensions")
	}
	if len(body) < 2 {
		return "", errors.New("truncated ClientHello extensions")
	}
	extensionsLen := int(binary.BigEndian.Uint16(body[:2]))
	body = body[2:]
	if len(body) < extensionsLen {
		return "", errors.New("truncated ClientHello extensions")
	}
	extensions := body[:extensionsLen]

	for len(extensions) >= 4 {
		extensionType := binary.BigEndian.Uint16(extensions[:2])
		extensionLen := int(binary.BigEndian.Uint16(extensions[2:4]))
		extensions = extensions[4:]
		if len(extensions) < extensionLen {
			return "", errors.New("truncated ClientHello extension")
		}
		extension := extensions[:extensionLen]
		extensions = extensions[extensionLen:]

		if extensionType == 0x0000 {
			return parseServerName(extension)
		}
	}

	return "", errors.New("ClientHello has no server name")
}

func parseServerName(extension []byte) (string, error) {
	if len(extension) < 2 {
		return "", errors.New("truncated server name extension")
	}
	listLen := int(binary.BigEndian.Uint16(extension[:2]))
	if len(extension) < 2+listLen {
		return "", errors.New("truncated server name list")
	}

	list := extension[2 : 2+listLen]
	for len(list) >= 3 {
		nameType := list[0]
		nameLen := int(binary.BigEndian.Uint16(list[1:3]))
		list = list[3:]
		if len(list) < nameLen {
			return "", errors.New("truncated server name")
		}
		name := string(list[:nameLen])
		list = list[nameLen:]
		if nameType == 0 {
			if name == "" {
				return "", errors.New("empty server name")
			}
			return name, nil
		}
	}

	return "", errors.New("server name extension has no host name")
}

func hostAllowed(policy *dto.EgressPolicyDTO, host string, port int) bool {
	if policy == nil || policy.Mode != ModeAllowlist {
		return false
	}

	for _, rule := range policy.Rules {
		pattern := normalizePattern(rule.Pattern)
		if pattern == "" {
			continue
		}

		// A "*.example.com" pattern is a suffix rule even when the caller used
		// the "domain" kind; Compile normalizes it the same way, so the two must
		// agree or the redirect would be installed and then deny every subdomain.
		_, wildcard := strings.CutPrefix(strings.TrimSpace(strings.ToLower(rule.Pattern)), "*.")
		if wildcard || rule.Kind == KindDomainSuffix {
			if (host == pattern || strings.HasSuffix(host, "."+pattern)) && portAllowed(rule.Ports, port) {
				return true
			}
			continue
		}
		if rule.Kind == KindDomain && host == pattern && portAllowed(rule.Ports, port) {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if withoutPort, _, err := net.SplitHostPort(host); err == nil {
		host = withoutPort
	}
	host = strings.ToLower(host)
	return strings.TrimSuffix(host, ".")
}

func normalizePattern(pattern string) string {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	pattern = strings.TrimPrefix(pattern, "*.")
	return strings.TrimSuffix(pattern, ".")
}

func portAllowed(ports []int, port int) bool {
	if len(ports) == 0 {
		return true
	}
	for _, candidate := range ports {
		if candidate == port {
			return true
		}
	}
	return false
}
