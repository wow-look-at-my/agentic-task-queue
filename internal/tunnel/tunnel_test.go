package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// start joins a client and a server with pipes, the way container stdio does.
func start(t *testing.T, handle Handler) *Client {
	t.Helper()
	upR, upW := io.Pipe()
	downR, downW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(ctx, upR, downW, handle)
	}()
	client, err := NewClient(downR, upW)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		_ = upR.Close()
		_ = downW.Close()
		<-served
	})
	return client
}

func echo(_ string, conn net.Conn) {
	_, _ = io.Copy(conn, conn)
}

func TestEchoStream(t *testing.T) {
	client := start(t, echo)
	stream, err := client.Dial("echo")
	require.NoError(t, err)
	defer stream.Close()

	_, err = stream.Write([]byte("hello tunnel"))
	require.NoError(t, err)
	require.NoError(t, stream.CloseWrite())
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Equal(t, "hello tunnel", string(got))
	assert.Equal(t, "tunnel", stream.LocalAddr().String())
	assert.Equal(t, "tunnel", stream.RemoteAddr().Network())
	require.NoError(t, stream.SetDeadline(time.Time{}))
	require.NoError(t, stream.SetReadDeadline(time.Time{}))
	require.NoError(t, stream.SetWriteDeadline(time.Time{}))
}

func TestTargetReachesHandler(t *testing.T) {
	targets := make(chan string, 1)
	client := start(t, func(target string, conn net.Conn) {
		targets <- target
		assert.Equal(t, "tunnel", conn.LocalAddr().String())
		assert.Equal(t, "tunnel", conn.RemoteAddr().String())
		assert.NoError(t, conn.SetDeadline(time.Time{}))
		assert.NoError(t, conn.SetReadDeadline(time.Time{}))
		assert.NoError(t, conn.SetWriteDeadline(time.Time{}))
	})
	stream, err := client.Dial("gateway")
	require.NoError(t, err)
	defer stream.Close()
	assert.Equal(t, "gateway", <-targets)
	// The handler returned, so the stream ends.
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestLargeTransferBothWays(t *testing.T) {
	client := start(t, echo)
	payload := make([]byte, 6<<20)
	_, err := rand.Read(payload)
	require.NoError(t, err)

	stream, err := client.Dial("echo")
	require.NoError(t, err)
	defer stream.Close()
	go func() {
		_, _ = stream.Write(payload)
		_ = stream.CloseWrite()
	}()
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(payload, got), "the payload must come back unchanged")
}

func TestManyStreamsAtOnce(t *testing.T) {
	client := start(t, echo)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stream, err := client.Dial("echo")
			if !assert.NoError(t, err) {
				return
			}
			defer stream.Close()
			want := fmt.Sprintf("stream %d", i)
			_, err = stream.Write([]byte(want))
			assert.NoError(t, err)
			assert.NoError(t, stream.CloseWrite())
			got, err := io.ReadAll(stream)
			assert.NoError(t, err)
			assert.Equal(t, want, string(got))
		}()
	}
	wg.Wait()
}

// serveHTTP runs an HTTP server on the streams and forwards a local port to it.
func serveHTTP(t *testing.T, handler http.Handler) string {
	t.Helper()
	ln := NewListener()
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	client := start(t, func(_ string, conn net.Conn) { ln.Handle(conn) })
	local, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = client.Forward(local, "gateway") }()
	t.Cleanup(func() {
		_ = local.Close()
		_ = srv.Close()
		_ = ln.Close()
	})
	assert.Equal(t, "tunnel", ln.Addr().String())
	return "http://" + local.Addr().String()
}

func TestHTTPThroughForward(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<18)
	base := serveHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			_, _ = w.Write(big)
		case "/upload":
			body, _ := io.ReadAll(r.Body)
			_, _ = fmt.Fprintf(w, "%d", len(body))
		default:
			_, _ = io.WriteString(w, "path="+r.URL.Path)
		}
	}))

	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(fmt.Sprintf("%s/n/%d", base, i))
			if !assert.NoError(t, err) {
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			assert.Equal(t, fmt.Sprintf("path=/n/%d", i), string(body))
		}()
	}
	wg.Wait()

	resp, err := http.Get(base + "/big")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.True(t, bytes.Equal(big, body))

	resp, err = http.Post(base+"/upload", "application/octet-stream", bytes.NewReader(big))
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, fmt.Sprint(len(big)), string(body))
}

func TestStreamingResponseArrivesLive(t *testing.T) {
	next := make(chan struct{})
	base := serveHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-next
		_, _ = io.WriteString(w, "second\n")
	}))
	resp, err := http.Get(base + "/stream")
	require.NoError(t, err)
	defer resp.Body.Close()
	buf := make([]byte, 6)
	_, err = io.ReadFull(resp.Body, buf)
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(buf))
	close(next)
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "second\n", string(rest))
}

func TestPeerGone(t *testing.T) {
	upR, upW := io.Pipe()
	downR, downW := io.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(context.Background(), upR, downW, echo)
	}()
	client, err := NewClient(downR, upW)
	require.NoError(t, err)

	stream, err := client.Dial("echo")
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Close(), "a second close is not an error")

	// The daemon side dies.
	require.NoError(t, downW.Close())
	require.NoError(t, upR.Close())
	select {
	case <-client.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not see that the peer is gone")
	}
	<-served
	_, err = client.Dial("echo")
	require.Error(t, err)
	_ = client.Close()
}

func TestNonConnectIsRefused(t *testing.T) {
	client := start(t, echo)
	req, err := http.NewRequest(http.MethodGet, "http://gateway/x", nil)
	require.NoError(t, err)
	resp, err := client.cc.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}

func TestListenerClose(t *testing.T) {
	ln := NewListener()
	require.NoError(t, ln.Close())
	require.NoError(t, ln.Close())
	_, err := ln.Accept()
	require.ErrorIs(t, err, net.ErrClosed)

	a, b := net.Pipe()
	defer b.Close()
	ln.Handle(a)
	_, err = a.Write([]byte("x"))
	require.Error(t, err, "a stream handed to a closed listener is closed")
}

func TestListenerCloseEndsOpenStream(t *testing.T) {
	ln := NewListener()
	a, b := net.Pipe()
	defer b.Close()
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		ln.Handle(a)
	}()
	conn, err := ln.Accept()
	require.NoError(t, err)
	require.NoError(t, ln.Close())
	select {
	case <-handled:
	case <-time.After(10 * time.Second):
		t.Fatal("Handle did not return after the listener closed")
	}
	_, err = conn.Write([]byte("x"))
	require.Error(t, err)
}

func TestServerStreamWriteAfterClose(t *testing.T) {
	released := make(chan net.Conn, 1)
	client := start(t, func(_ string, conn net.Conn) {
		_ = conn.Close()
		released <- conn
	})
	stream, err := client.Dial("x")
	require.NoError(t, err)
	defer stream.Close()
	conn := <-released
	_, err = conn.Write([]byte("late"))
	require.ErrorIs(t, err, net.ErrClosed)
}
