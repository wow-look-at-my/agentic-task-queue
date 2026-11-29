// Package egress is the HTTP forward proxy of a sandbox. It reaches only the hosts on its list, and an empty list means no host at all.
package egress

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Proxy forwards CONNECT tunnels and plain HTTP requests to allowed hosts.
type Proxy struct {
	// Allow holds host names. An entry is an exact lower-case host name, or "*." and a suffix.
	Allow []string
	// Dial opens the outbound connection. Nil means a direct dial.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Note hears each target with the verdict. It can be nil.
	Note func(host, port string, allowed bool)

	once      sync.Once
	transport *http.Transport
}

// IsProxyRequest reports whether a request asks for forwarding.
func IsProxyRequest(r *http.Request) bool {
	return r.Method == http.MethodConnect || r.URL.IsAbs()
}

func (p *Proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if p.Dial != nil {
		return p.Dial(ctx, network, addr)
	}
	d := net.Dialer{Timeout: 30 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// Allowed reports whether the proxy forwards to a host and a port.
func (p *Proxy) Allowed(host, port string) bool {
	if port != "443" && port != "80" {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, entry := range p.Allow {
		if entry == host {
			return true
		}
		// The suffix keeps its dot, so the entry does not match the bare domain or a longer name that only ends the same.
		if suffix, ok := strings.CutPrefix(entry, "*"); ok && strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

// split separates a target into a host and a port.
func split(target, defaultPort string) (host, port string) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return strings.Trim(target, "[]"), defaultPort
	}
	return host, port
}

// permit checks one target and reports it. It answers the refusal itself.
func (p *Proxy) permit(w http.ResponseWriter, host, port string) bool {
	allowed := p.Allowed(host, port)
	if p.Note != nil {
		p.Note(host, port, allowed)
	}
	if !allowed {
		http.Error(w, fmt.Sprintf("egress to %s:%s is not allowed by the task queue configuration", host, port), http.StatusForbidden)
	}
	return allowed
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect:
		p.connect(w, r)
	case r.URL.IsAbs() && r.URL.Scheme == "http":
		p.forward(w, r)
	case r.URL.IsAbs():
		http.Error(w, "the proxy forwards "+r.URL.Scheme+" only through CONNECT", http.StatusBadRequest)
	default:
		http.Error(w, "this is a forward proxy; the request names no target", http.StatusBadRequest)
	}
}

// connect joins the client to an allowed target and copies bytes both ways.
func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port := split(r.Host, "443")
	if !p.permit(w, host, port) {
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "the proxy cannot take over this connection", http.StatusInternalServerError)
		return
	}
	upstream, err := p.dial(r.Context(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		http.Error(w, fmt.Sprintf("cannot reach %s:%s: %v", host, port, err), http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, buffered)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	// The first direction to end closes both sides, which ends the other copy.
	<-done
	_ = upstream.Close()
	_ = client.Close()
	<-done
}

var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func strip(h http.Header) {
	for _, name := range hopByHop {
		h.Del(name)
	}
}

// forward sends one plain HTTP request to an allowed target. It does not follow a redirect.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	host, port := split(r.URL.Host, "80")
	if !p.permit(w, host, port) {
		return
	}
	p.once.Do(func() {
		// The proxy settings of the host environment must not apply here.
		p.transport = &http.Transport{Proxy: nil, DialContext: p.dial}
	})
	out := r.Clone(r.Context())
	out.RequestURI = ""
	strip(out.Header)
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, fmt.Sprintf("cannot reach %s:%s: %v", host, port, err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	strip(resp.Header)
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
