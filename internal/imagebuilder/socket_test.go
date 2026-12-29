package imagebuilder

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// socket hands on to the address to until the test ends.
func socket(t *testing.T, to string) (path string, stop func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "s") // the path of a socket is short
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, "s.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil { // of a container before
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveSocket(ctx, path, to) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the socket ended: %v", err)
		}
		os.RemoveAll(dir)
	})
	t.Cleanup(stop)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 && fi.Mode().Perm() == 0o666 {
			return path, stop
		}
		if time.Now().After(end) {
			t.Fatal("there is no socket")
		}
	}
}

func dial(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	return c.(*net.UnixConn)
}

// All bytes pass in both directions, many connections at once, and the end of what one
// side sends does not cut off the answer.
func TestTheSocketHandsOnEveryByte(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				got, _ := io.ReadAll(c) // answers only after the end of the question
				_, _ = c.Write(got)
			}()
		}
	}()
	path, _ := socket(t, l.Addr().String())
	var wg sync.WaitGroup
	for range 20 {
		c := dial(t, path)
		wg.Go(func() {
			sent := make([]byte, 1<<20)
			_, _ = rand.Read(sent)
			if _, err := c.Write(sent); err != nil {
				t.Error(err)
			}
			_ = c.CloseWrite()
			if got, err := io.ReadAll(c); err != nil || !bytes.Equal(got, sent) {
				t.Errorf("%d bytes came back, %v", len(got), err)
			}
		})
	}
	wg.Wait()
}

func TestTheSocketEndsWithEitherSide(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	path, stop := socket(t, l.Addr().String())
	ends := func(what string, c net.Conn) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		_, err := c.Read(make([]byte, 1))
		if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
			t.Errorf("%s: %v", what, err)
		}
	}
	accept := func() net.Conn {
		t.Helper()
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	client := dial(t, path)
	server := accept()
	client.Close()
	ends("the builder hears of a client that went", server)
	client = dial(t, path)
	accept().Close()
	ends("the client hears of a builder that went", client)
	client = dial(t, path)
	accept()
	stop()
	ends("the end of the socket", client)
	// Without a builder behind it, it does not hold the client.
	l.Close()
	path, _ = socket(t, l.Addr().String())
	ends("no builder", dial(t, path))
}

func TestTheSocketNeedsAPort(t *testing.T) {
	if code := SocketMain(t.Context(), func(string) string { return "" }); code != 2 {
		t.Errorf("without a port it ends with %d", code)
	}
}
