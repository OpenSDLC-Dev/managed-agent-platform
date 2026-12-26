package dialguard

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// PublicTransport opens one checked public connection per HTTPS request.
// Callers validate the URL before use and must close the response body.
type PublicTransport struct{ *http.Transport }

func NewPublicTransport(config *tls.Config) *PublicTransport {
	return &PublicTransport{&http.Transport{
		DialContext:            PublicDialContext,
		TLSClientConfig:        config,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
		TLSHandshakeTimeout:    5 * time.Second,
	}}
}

func (t *PublicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.RoundTripChecked(req, nil)
}

// RoundTripChecked calls begin after TLS, at the first application write.
// Its release runs as soon as that write returns, before waiting for a reply.
func (t *PublicTransport) RoundTripChecked(req *http.Request, begin func() (release func(), err error)) (*http.Response, error) {
	if u := req.URL; u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Port() != "" && u.Port() != "443") || t.Proxy != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, ErrRefused
	}
	// Transport.RoundTrip detaches the dial from request cancellation so
	// another request can reuse the connection. There is no reuse here.
	tr := t.Transport
	if begin != nil {
		tr = t.Transport.Clone()
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return t.dialChecked(ctx, network, addr, req.URL.Hostname(), begin)
		}
	}
	conn, err := tr.NewClientConn(req.Context(), "https", net.JoinHostPort(req.URL.Hostname(), "443"))
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	res, err := conn.RoundTrip(req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	res.Body = &connectionBody{res.Body, conn}
	return res, nil
}

type connectionBody struct {
	io.ReadCloser
	conn *http.ClientConn
}

func (b *connectionBody) Close() error {
	defer b.conn.Close()
	return b.ReadCloser.Close()
}

// Wrap the established TLS connection, so only HTTP request bytes can
// release the guard. httptrace.WroteRequest can run before a buffered flush.
func (t *PublicTransport) dialChecked(ctx context.Context, network, addr, host string, begin func() (func(), error)) (net.Conn, error) {
	raw, err := t.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{}
	if t.TLSClientConfig != nil {
		config = t.TLSClientConfig.Clone()
	}
	config.ServerName = host
	config.NextProtos = []string{"http/1.1"}
	conn := tls.Client(raw, config)
	handshake, cancel := context.WithTimeout(ctx, t.TLSHandshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(handshake); err != nil {
		raw.Close()
		return nil, err
	}
	return &checkedConn{Conn: conn, begin: begin}, nil
}

type checkedConn struct {
	net.Conn
	once  sync.Once
	begin func() (func(), error)
	err   error
}

func (c *checkedConn) Write(b []byte) (n int, err error) {
	if len(b) == 0 {
		return 0, nil
	}
	first := false
	c.once.Do(func() {
		first = true
		release, err := c.begin()
		if err != nil {
			c.err = err
			return
		}
		defer release()
		// This socket serves just one small POST. Bound how long a slow
		// peer can hold the dispatch lock even during the first write.
		if c.err = c.SetWriteDeadline(time.Now().Add(2 * time.Second)); c.err == nil {
			n, c.err = c.Conn.Write(b)
		}
	})
	if first || c.err != nil {
		return n, c.err
	}
	return c.Conn.Write(b)
}
