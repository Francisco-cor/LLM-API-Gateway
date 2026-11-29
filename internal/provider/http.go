package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// sharedTransport is tuned for high throughput gateway -> upstream LLM providers.
// MaxIdleConns and KeepAlive reduce TLS handshake latency at 10k rps.
var sharedTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   20,
	MaxConnsPerHost:       100,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   5 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	ForceAttemptHTTP2:     true,
}

// HTTPOptions hardens the upstream transport for one provider.
type HTTPOptions struct {
	// AllowPrivate permits DNS names that resolve to loopback or private
	// addresses. Literal IPs are checked at config load because the operator
	// typed them; resolving a hostname at dial time is where rebinding is
	// possible, so that is where the strict check applies.
	AllowPrivate bool
	// StreamIdleTimeout bounds the gap between upstream stream bytes. Zero
	// keeps defaultStreamIdleTimeout.
	StreamIdleTimeout time.Duration
}

func (o HTTPOptions) streamIdle() time.Duration {
	if o.StreamIdleTimeout > 0 {
		return o.StreamIdleTimeout
	}
	return defaultStreamIdleTimeout
}

// newHTTPClient builds a non-streaming client with the provider's dial policy.
func newHTTPClient(timeout time.Duration, opts HTTPOptions) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     newProviderTransport(opts),
		CheckRedirect: refuseProviderRedirect,
	}
}

// newStreamHTTPClient has no overall client timeout: http.Client.Timeout
// includes body reads, which would cut long generations mid-stream. Header
// timeouts still fail fast, and the per-request context carries cancellation.
func newStreamHTTPClient(opts HTTPOptions) *http.Client {
	transport := newProviderTransport(opts)
	transport.ResponseHeaderTimeout = 15 * time.Second
	return &http.Client{
		Timeout:       0,
		Transport:     transport,
		CheckRedirect: refuseProviderRedirect,
	}
}

// newProviderTransport clones the tuned transport and replaces the dialer with
// the SSRF guard. Proxies are deliberately not used: an HTTP proxy resolves the
// target itself, so dial-time pinning would no longer protect anyone. Route
// provider egress with network policy instead.
func newProviderTransport(opts HTTPOptions) *http.Transport {
	transport := sharedTransport.Clone()
	transport.Proxy = nil
	transport.DialContext = guardedDialContext(opts.AllowPrivate)
	return transport
}

// ErrBlockedEndpoint reports a provider endpoint that resolves to an address
// the gateway refuses to dial (metadata, loopback/private without
// allow_private, link-local, multicast).
var ErrBlockedEndpoint = errors.New("provider endpoint resolves to a blocked address")

// ErrRedirectNotAllowed reports a provider redirect. Following it would replay
// the request (and its Authorization header) to an address that was never
// validated, so the gateway fails the call instead.
var ErrRedirectNotAllowed = errors.New("provider redirects are not followed")

// providerLookupIP is replaceable in tests to simulate DNS rebinding.
var providerLookupIP = net.DefaultResolver.LookupIPAddr

func refuseProviderRedirect(*http.Request, []*http.Request) error {
	return ErrRedirectNotAllowed
}

// newTransportError wraps a transport failure. Blocked endpoints and refused
// redirects are permanent: retrying the same provider would choose the same
// address again.
func newTransportError(name string, err error) *ProviderError {
	return &ProviderError{
		ProviderName: name,
		Message:      err.Error(),
		Retryable:    !isBlockedTransportError(err),
		Cause:        err,
	}
}

func isBlockedTransportError(err error) bool {
	return errors.Is(err, ErrBlockedEndpoint) || errors.Is(err, ErrRedirectNotAllowed)
}

// guardedDialContext resolves the host, validates every resolved address, and
// dials a pinned literal IP. Pinning defeats DNS rebinding between validation
// and the connection.
func guardedDialContext(allowPrivate bool) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, literal, err := resolveDialIPs(ctx, host)
		if err != nil {
			return nil, err
		}
		allowed := make([]net.IP, 0, len(ips))
		for _, ip := range ips {
			if isMetadataDialIP(ip) {
				return nil, fmt.Errorf("%w: %s is a cloud metadata address", ErrBlockedEndpoint, host)
			}
			// Literal addresses were validated at config load; a DNS name that
			// now maps to a private address is the rebinding attack this guard
			// exists for.
			if !literal && !allowPrivate && isBlockedDialIP(ip) {
				return nil, fmt.Errorf("%w: %s resolves to %s", ErrBlockedEndpoint, host, ip)
			}
			if network == "tcp4" && ip.To4() == nil {
				continue
			}
			if network == "tcp6" && ip.To4() != nil {
				continue
			}
			allowed = append(allowed, ip)
		}
		if len(allowed) == 0 {
			return nil, fmt.Errorf("%w: %s has no address for %s", ErrBlockedEndpoint, host, network)
		}
		var lastErr error
		for _, ip := range allowed {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, err
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func resolveDialIPs(ctx context.Context, host string) ([]net.IP, bool, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, true, nil
	}
	addrs, err := providerLookupIP(ctx, host)
	if err != nil {
		return nil, false, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		ips = append(ips, addr.IP)
	}
	if len(ips) == 0 {
		return nil, false, fmt.Errorf("provider host %q resolved to no addresses", host)
	}
	return ips, false, nil
}

func isBlockedDialIP(ip net.IP) bool {
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

func isMetadataDialIP(ip net.IP) bool {
	for _, raw := range []string{"169.254.169.254", "100.100.100.200", "fd00:ec2::254"} {
		if ip.Equal(net.ParseIP(raw)) {
			return true
		}
	}
	return false
}

// ErrStreamIdle reports an upstream stream that stopped sending bytes. It is
// not retryable: response headers were already received, so retrying could
// duplicate a partially delivered completion.
var ErrStreamIdle = errors.New("upstream stream idle timeout")

// defaultStreamIdleTimeout bounds the gap between upstream stream bytes.
// http.Client.Timeout cannot cover streams because it also caps the total
// generation time; this guard only catches headers-then-stall upstreams
// (half-open TCP, overloaded backend) that would otherwise pin the handler.
const defaultStreamIdleTimeout = 90 * time.Second

// newStreamBody applies the idle guard to an SSE response body. A non-positive
// timeout keeps the default.
func newStreamBody(body io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if timeout <= 0 {
		timeout = defaultStreamIdleTimeout
	}
	return newIdleTimeoutBody(body, timeout)
}

// idleTimeoutBody closes the underlying stream when no bytes arrive within
// timeout, unblocking a pending Read with ErrStreamIdle.
type idleTimeoutBody struct {
	body    io.ReadCloser
	timeout time.Duration

	mu     sync.Mutex
	timer  *time.Timer
	err    error
	closed bool
}

func newIdleTimeoutBody(body io.ReadCloser, timeout time.Duration) *idleTimeoutBody {
	guard := &idleTimeoutBody{body: body, timeout: timeout}
	if timeout > 0 {
		guard.timer = time.AfterFunc(timeout, guard.expire)
	}
	return guard
}

func (g *idleTimeoutBody) expire() {
	g.mu.Lock()
	if g.closed || g.err != nil {
		g.mu.Unlock()
		return
	}
	g.err = ErrStreamIdle
	g.mu.Unlock()
	// Closing an HTTP response body unblocks reads that are waiting on the
	// upstream socket; Read then reports ErrStreamIdle instead of a bare
	// "read on closed response body".
	_ = g.body.Close()
}

func (g *idleTimeoutBody) Read(p []byte) (int, error) {
	n, err := g.body.Read(p)
	g.mu.Lock()
	defer g.mu.Unlock()
	if n > 0 {
		if g.timer != nil {
			g.timer.Reset(g.timeout)
		}
		return n, nil
	}
	if g.err != nil {
		return 0, g.err
	}
	return n, err
}

func (g *idleTimeoutBody) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	if g.timer != nil {
		g.timer.Stop()
	}
	g.mu.Unlock()
	return g.body.Close()
}

// buffer pool for JSON encoding to avoid repeated allocations at high RPS.
var bufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// marshalJSON encodes v to JSON using a pooled buffer (Fase 10: json pooled buffers).
// It is semantically equivalent to json.Marshal but reuses buffers.
func marshalJSON(v any) ([]byte, error) {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufPool.Put(buf)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	// json.Encoder adds trailing newline; trim it to match json.Marshal output
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, nil
}

// pooledBuffer helper for response encoding (exported for proxy use).
func GetPooledBuffer() *bytes.Buffer {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func PutPooledBuffer(buf *bytes.Buffer) {
	bufPool.Put(buf)
}

const maxProviderResponseSize = 8 << 20

// readProviderResponse bounds upstream payloads so a malformed or compromised
// provider cannot make the gateway allocate without limit.
func readProviderResponse(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxProviderResponseSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxProviderResponseSize {
		return nil, fmt.Errorf("provider response exceeds %d bytes", maxProviderResponseSize)
	}
	return data, nil
}

const maxProviderErrorMessage = 4096

// providerErrorMessage extracts the useful provider error field and bounds
// the fallback body. Upstream errors are logged and returned to callers, so a
// provider must not be able to flood logs/responses with an arbitrarily large
// or echoed payload.
func providerErrorMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if envelope.Error.Message != "" {
			return truncateProviderError(envelope.Error.Message)
		}
		if envelope.Message != "" {
			return truncateProviderError(envelope.Message)
		}
	}
	return truncateProviderError(string(body))
}

func truncateProviderError(message string) string {
	message = strings.TrimSpace(message)
	if len(message) <= maxProviderErrorMessage {
		return message
	}
	return message[:maxProviderErrorMessage] + "…"
}
