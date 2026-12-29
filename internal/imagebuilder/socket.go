package imagebuilder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// SocketCommand is the command of this service's binary that makes a builder's socket in
// SocketVolume (Script). Containers that nodes-control has are on no network with their
// builder, and buildkitd takes TLS on TCP alone, not on a socket. So this hands on each
// connection to its TLS port and knows nothing of it: who comes through the socket needs a
// certificate as on the network (keys.go).
const SocketCommand = "builder-socket"

const (
	// maxConnections bounds what the socket holds open; a build has a few.
	maxConnections = 512
	dialWithin     = 10 * time.Second
)

// SocketMain runs SocketCommand until ctx ends.
func SocketMain(ctx context.Context, getenv func(string) string) int {
	_, port, err := net.SplitHostPort(strings.TrimPrefix(getenv(envListen), "tcp://"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "qits-release %s: %s names no port of the builder\n", SocketCommand, envListen)
		return 2
	}
	if err := serveSocket(ctx, strings.TrimPrefix(Shared, "unix://"), net.JoinHostPort("127.0.0.1", port)); err != nil {
		fmt.Fprintf(os.Stderr, "qits-release %s: %v\n", SocketCommand, err)
		return 1
	}
	return 0
}

// serveSocket hands on what connects to the socket at path to the address to.
func serveSocket(ctx context.Context, path, to string) error {
	// The one of a container before: the volume stays.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	defer l.Close()
	// A step may run as another user, and no owner keeps anybody out: the certificate does.
	if err := os.Chmod(path, 0o666); err != nil {
		return err
	}
	slots := make(chan struct{}, maxConnections)
	for {
		c, err := l.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			handOn(ctx, c.(*net.UnixConn), to)
		}()
	}
}

func handOn(ctx context.Context, from *net.UnixConn, address string) {
	defer from.Close()
	c, err := (&net.Dialer{Timeout: dialWithin}).DialContext(ctx, "tcp", address)
	if err != nil {
		return
	}
	defer c.Close()
	to := c.(*net.TCPConn)
	stop := context.AfterFunc(ctx, func() { from.Close(); to.Close() })
	defer stop()
	// The end of one direction leaves the other open, but for a failed one.
	pass := func(dst interface {
		io.WriteCloser
		CloseWrite() error
	}, src io.ReadCloser) {
		if _, err := io.Copy(dst, src); err != nil || dst.CloseWrite() != nil {
			dst.Close()
			src.Close()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { pass(to, from) })
	wg.Go(func() { pass(from, to) })
	wg.Wait()
}
