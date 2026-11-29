// client.go holds Client.

package tunnel

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

// Client opens streams. It runs on the side that starts connections.
type Client struct {
	conn *pairConn
	cc   *http2.ClientConn
	ctx  context.Context
	stop context.CancelFunc
}

// NewClient starts the client end over a reader and a writer.
func NewClient(r io.ReadCloser, w io.WriteCloser) (*Client, error) {
	conn := newPairConn(r, w)
	tr := &http2.Transport{AllowHTTP: true}
	cc, err := tr.NewClientConn(conn)
	if err != nil {
		return nil, fmt.Errorf("tunnel: start client: %w", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Client{conn: conn, cc: cc, ctx: ctx, stop: stop}, nil
}

// Done is closed when the peer is gone.
func (c *Client) Done() <-chan struct{} { return c.conn.done }

// Close ends every stream and the pair.
func (c *Client) Close() error {
	c.stop()
	return c.conn.Close()
}

// Dial opens one stream to a named target on the server.
//
// Close on the stream is abrupt. Call CloseWrite and read to the end for an orderly finish.
func (c *Client) Dial(target string) (*Stream, error) {
	ctx, cancel := context.WithCancel(c.ctx)
	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodConnect, "http://"+target, pr)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("tunnel: open stream to %s: %w", target, err)
	}
	req.ContentLength = -1
	resp, err := c.cc.RoundTrip(req)
	if err != nil {
		cancel()
		_ = pw.Close()
		return nil, fmt.Errorf("tunnel: open stream to %s: %w", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		_ = pw.Close()
		_ = resp.Body.Close()
		return nil, fmt.Errorf("tunnel: open stream to %s: the server answered %s", target, resp.Status)
	}
	return &Stream{r: resp.Body, w: pw, cancel: cancel}, nil
}

// Forward accepts local connections and joins each to a new stream. It
// returns when the listener fails.
func (c *Client) Forward(ln net.Listener, target string) error {
	for {
		local, err := ln.Accept()
		if err != nil {
			return err
		}
		go c.join(local, target)
	}
}

// join copies both ways until the server ends the stream.
func (c *Client) join(local net.Conn, target string) {
	defer local.Close()
	stream, err := c.Dial(target)
	if err != nil {
		return
	}
	defer stream.Close()
	var up sync.WaitGroup
	up.Add(1)
	go func() {
		defer up.Done()
		_, _ = io.Copy(stream, local)
		_ = stream.CloseWrite()
	}()
	_, _ = io.Copy(local, stream)
	// The server is done with the stream. Unblock the upward copy, which reads the local side.
	_ = local.Close()
	up.Wait()
}

// Stream is the client end of one stream.
type Stream struct {
	r      io.ReadCloser
	w      *io.PipeWriter
	cancel context.CancelFunc
	once   sync.Once
}

func (s *Stream) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *Stream) Write(p []byte) (int, error) { return s.w.Write(p) }

// CloseWrite tells the server that no more bytes come.
func (s *Stream) CloseWrite() error { return s.w.Close() }

// Close drops the stream at once.
func (s *Stream) Close() error {
	s.once.Do(func() {
		_ = s.w.Close()
		_ = s.r.Close()
		s.cancel()
	})
	return nil
}

func (s *Stream) LocalAddr() net.Addr              { return addr{} }
func (s *Stream) RemoteAddr() net.Addr             { return addr{} }
func (s *Stream) SetDeadline(time.Time) error      { return nil }
func (s *Stream) SetReadDeadline(time.Time) error  { return nil }
func (s *Stream) SetWriteDeadline(time.Time) error { return nil }
