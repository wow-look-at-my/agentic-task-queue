package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllowed(t *testing.T) {
	p := &Proxy{Allow: []string{"proxy.golang.org", "*.npmjs.org", "10.0.0.5"}}
	cases := []struct {
		host string
		port string
		want bool
	}{
		{"proxy.golang.org", "443", true},
		{"proxy.golang.org", "80", true},
		{"PROXY.Golang.Org.", "443", true},
		{"proxy.golang.org", "8443", false},
		{"proxy.golang.org", "", false},
		{"golang.org", "443", false},
		{"evil-proxy.golang.org.attacker.test", "443", false},
		{"registry.npmjs.org", "443", true},
		{"a.b.npmjs.org", "443", true},
		{"npmjs.org", "443", false},
		{"badnpmjs.org", "443", false},
		{"10.0.0.5", "443", true},
		{"10.0.0.6", "443", false},
		{"127.0.0.1", "443", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, p.Allowed(c.host, c.port), "%s:%s", c.host, c.port)
	}
	assert.False(t, (&Proxy{}).Allowed("proxy.golang.org", "443"), "an empty list allows no host")
}

func TestSplit(t *testing.T) {
	host, port := split("example.test:8443", "443")
	assert.Equal(t, "example.test", host)
	assert.Equal(t, "8443", port)
	host, port = split("example.test", "80")
	assert.Equal(t, "example.test", host)
	assert.Equal(t, "80", port)
	host, port = split("[::1]", "443")
	assert.Equal(t, "::1", host)
	assert.Equal(t, "443", port)
}

// rig is a proxy whose outbound connections all land on one local listener.
type rig struct {
	proxy  *Proxy
	url    string
	mu     sync.Mutex
	dialed []string
	notes  []string
}

func newRig(t *testing.T, target net.Addr, allow ...string) *rig {
	t.Helper()
	r := &rig{}
	r.proxy = &Proxy{
		Allow: allow,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			r.mu.Lock()
			r.dialed = append(r.dialed, addr)
			r.mu.Unlock()
			if target == nil {
				return nil, errors.New("no route")
			}
			var d net.Dialer
			return d.DialContext(ctx, network, target.String())
		},
		Note: func(host, port string, allowed bool) {
			r.mu.Lock()
			r.notes = append(r.notes, fmt.Sprintf("%s:%s %v", host, port, allowed))
			r.mu.Unlock()
		},
	}
	srv := httptest.NewServer(r.proxy)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	return r
}

func (r *rig) client(t *testing.T) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse(r.url)
	require.NoError(t, err)
	return &http.Client{
		Transport:     &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// connect sends a CONNECT request by hand. It returns the connection, the status and the body of the answer.
func (r *rig) connect(t *testing.T, target string) (net.Conn, *bufio.Reader, int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	require.NoError(t, err)
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	require.NoError(t, err)
	if resp.StatusCode == http.StatusOK {
		return conn, reader, resp.StatusCode, ""
	}
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return conn, reader, resp.StatusCode, string(body)
}

func echoServer(t *testing.T) net.Addr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr()
}

func TestConnectAllowed(t *testing.T) {
	r := newRig(t, echoServer(t), "example.test")
	conn, reader, status, _ := r.connect(t, "example.test:443")
	require.Equal(t, http.StatusOK, status)

	_, err := io.WriteString(conn, "ping through the tunnel\n")
	require.NoError(t, err)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "ping through the tunnel\n", line)

	require.NoError(t, conn.Close())
	assert.Equal(t, []string{"example.test:443"}, r.dialed)
	assert.Equal(t, []string{"example.test:443 true"}, r.notes)
}

func TestConnectRefused(t *testing.T) {
	r := newRig(t, echoServer(t), "example.test")
	for _, target := range []string{"other.test:443", "example.test:22", "127.0.0.1:443"} {
		_, _, status, body := r.connect(t, target)
		assert.Equal(t, http.StatusForbidden, status, target)
		assert.Contains(t, body, "is not allowed by the task queue configuration")
	}
	assert.Empty(t, r.dialed, "a refused target is never dialed")
	assert.Equal(t, []string{"other.test:443 false", "example.test:22 false", "127.0.0.1:443 false"}, r.notes)
}

func TestConnectDialFailure(t *testing.T) {
	r := newRig(t, nil, "example.test")
	_, _, status, body := r.connect(t, "example.test:443")
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Contains(t, body, "cannot reach example.test:443: no route")
}

func TestConnectDefaultPort(t *testing.T) {
	r := newRig(t, echoServer(t), "example.test")
	_, _, status, _ := r.connect(t, "example.test")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{"example.test:443"}, r.dialed)
}

func TestConnectNeedsHijacker(t *testing.T) {
	p := &Proxy{Allow: []string{"example.test"}}
	req := httptest.NewRequest(http.MethodConnect, "example.test:443", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestPlainHTTP(t *testing.T) {
	var got http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got = req.Header.Clone()
		switch req.URL.Path {
		case "/redirect":
			http.Redirect(w, req, "http://elsewhere.test/", http.StatusFound)
		default:
			w.Header().Set("Proxy-Authenticate", "nope")
			w.Header().Set("X-Origin", "yes")
			body, _ := io.ReadAll(req.Body)
			_, _ = fmt.Fprintf(w, "%s %s %s", req.Method, req.URL.Path, body)
		}
	}))
	defer origin.Close()
	r := newRig(t, origin.Listener.Addr(), "example.test")
	client := r.client(t)

	req, err := http.NewRequest(http.MethodPost, "http://example.test/pkg?x=1", strings.NewReader("payload"))
	require.NoError(t, err)
	req.Header.Set("Proxy-Authorization", "secret")
	req.Header.Set("X-Keep", "kept")
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "POST /pkg payload", string(body))
	assert.Equal(t, "yes", resp.Header.Get("X-Origin"))
	assert.Empty(t, resp.Header.Get("Proxy-Authenticate"))
	assert.Empty(t, got.Get("Proxy-Authorization"), "a proxy header is not forwarded")
	assert.Equal(t, "kept", got.Get("X-Keep"))

	resp, err = client.Get("http://example.test/redirect")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusFound, resp.StatusCode, "the proxy hands a redirect to the client")

	resp, err = client.Get("http://other.test/")
	require.NoError(t, err)
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, string(body), "egress to other.test:80 is not allowed")
	require.NotEmpty(t, r.dialed)
	for _, addr := range r.dialed {
		assert.Equal(t, "example.test:80", addr, "only the allowed host is dialed")
	}
}

func TestPlainHTTPDialFailure(t *testing.T) {
	r := newRig(t, nil, "example.test")
	resp, err := r.client(t).Get("http://example.test/")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
}

func TestNotAProxyRequest(t *testing.T) {
	p := &Proxy{Allow: []string{"example.test"}}

	plain := httptest.NewRequest(http.MethodGet, "/local/path", nil)
	assert.False(t, IsProxyRequest(plain))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, plain)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	secure := httptest.NewRequest(http.MethodGet, "https://example.test/", nil)
	assert.True(t, IsProxyRequest(secure))
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, secure)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "only through CONNECT")

	assert.True(t, IsProxyRequest(httptest.NewRequest(http.MethodConnect, "example.test:443", nil)))
}

func TestDefaultDialer(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer origin.Close()
	host, port, err := net.SplitHostPort(origin.Listener.Addr().String())
	require.NoError(t, err)
	p := &Proxy{}
	conn, err := p.dial(context.Background(), "tcp", net.JoinHostPort(host, port))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}
