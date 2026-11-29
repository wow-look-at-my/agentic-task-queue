// Package tunnel carries many byte streams over one reader and writer pair.
//
// The pair is the stdio of a container that has no network. Each stream is an
// HTTP/2 CONNECT request, so the streams get flow control from the protocol.
package tunnel

import (
	"io"
	"net"
	"sync"
	"time"
)

// addr is the address of every tunnel end.
type addr struct{}

func (addr) Network() string { return "tunnel" }
func (addr) String() string  { return "tunnel" }

// pairConn makes one net.Conn from a reader and a writer.
type pairConn struct {
	r    io.ReadCloser
	w    io.WriteCloser
	once sync.Once
	done chan struct{}
}

func newPairConn(r io.ReadCloser, w io.WriteCloser) *pairConn {
	return &pairConn{r: r, w: w, done: make(chan struct{})}
}

// Read marks the pair as ended when the reader fails, because the peer is gone.
func (c *pairConn) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil {
		c.once.Do(func() { close(c.done) })
	}
	return n, err
}

func (c *pairConn) Write(p []byte) (int, error) { return c.w.Write(p) }

func (c *pairConn) Close() error {
	c.once.Do(func() { close(c.done) })
	werr := c.w.Close()
	rerr := c.r.Close()
	if werr != nil {
		return werr
	}
	return rerr
}

func (c *pairConn) LocalAddr() net.Addr              { return addr{} }
func (c *pairConn) RemoteAddr() net.Addr             { return addr{} }
func (c *pairConn) SetDeadline(time.Time) error      { return nil }
func (c *pairConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pairConn) SetWriteDeadline(time.Time) error { return nil }
