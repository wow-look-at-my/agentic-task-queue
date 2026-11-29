// server.go holds Handler.

package tunnel

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

// Handler serves one stream. The stream ends when the handler returns.
type Handler func(target string, conn net.Conn)

// Serve runs the server end over a reader and a writer. It returns when the pair ends.
func Serve(ctx context.Context, r io.ReadCloser, w io.WriteCloser, handle Handler) {
	conn := newPairConn(r, w)
	srv := &http2.Server{MaxConcurrentStreams: 1000}
	srv.ServeConn(conn, &http2.ServeConnOpts{
		Context: ctx,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "the tunnel takes CONNECT only", http.StatusMethodNotAllowed)
				return
			}
			fl, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "the tunnel needs a flusher", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			s := &serverStream{body: r.Body, w: w, fl: fl}
			handle(r.Host, s)
			_ = s.Close()
		}),
	})
}

// serverStream is the server end of one stream.
type serverStream struct {
	body io.ReadCloser
	w    http.ResponseWriter
	fl   http.Flusher
	// mu makes Close wait for a write in flight. A write after the handler returns is a panic in the library.
	mu     sync.Mutex
	closed bool
}

func (s *serverStream) Read(p []byte) (int, error) { return s.body.Read(p) }

func (s *serverStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, net.ErrClosed
	}
	n, err := s.w.Write(p)
	if err == nil {
		s.fl.Flush()
	}
	return n, err
}

func (s *serverStream) Close() error {
	// Unblock a reader first, so a handler that waits on a read can return.
	err := s.body.Close()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return err
}

func (s *serverStream) LocalAddr() net.Addr              { return addr{} }
func (s *serverStream) RemoteAddr() net.Addr             { return addr{} }
func (s *serverStream) SetDeadline(time.Time) error      { return nil }
func (s *serverStream) SetReadDeadline(time.Time) error  { return nil }
func (s *serverStream) SetWriteDeadline(time.Time) error { return nil }

// Listener hands streams to a server that reads from a net.Listener.
type Listener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

// NewListener makes an open listener.
func NewListener() *Listener {
	return &Listener{ch: make(chan net.Conn), done: make(chan struct{})}
}

// Handle gives a stream to Accept. It returns after the acceptor closes the stream.
func (l *Listener) Handle(conn net.Conn) {
	wrapped := &notifyConn{Conn: conn, closed: make(chan struct{})}
	select {
	case l.ch <- wrapped:
	case <-l.done:
		_ = conn.Close()
		return
	}
	select {
	case <-wrapped.closed:
	case <-l.done:
		_ = wrapped.Close()
	}
}

// Accept returns the next stream.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops Accept and ends the streams still open.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr returns the tunnel address.
func (l *Listener) Addr() net.Addr { return addr{} }

// notifyConn signals when its owner closes it.
type notifyConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *notifyConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}
