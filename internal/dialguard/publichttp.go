package dialguard

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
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

// RoundTripChecked runs check after DNS and TLS, just before the first
// request byte. A failed check closes the connection without sending.
func (t *PublicTransport) RoundTripChecked(req *http.Request, check func() error) (*http.Response, error) {
	if u := req.URL; u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Port() != "" && u.Port() != "443") || t.Proxy != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, ErrRefused
	}
	// Transport.RoundTrip detaches the dial from request cancellation so
	// another request can reuse the connection. There is no reuse here.
	conn, err := t.NewClientConn(req.Context(), "https", net.JoinHostPort(req.URL.Hostname(), "443"))
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	if check != nil {
		if err := check(); err != nil {
			conn.Close()
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, err
		}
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
