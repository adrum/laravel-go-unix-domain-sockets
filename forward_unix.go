//go:build unix

package unixsocket

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxPath is the longest socket path every Unix-like system accepts: macOS
// and the BSDs leave room for 103 bytes, and Linux for 107.
const maxPath = 103

// dialTimeout is how long a connection waits for the server to start
// listening, as it does while the application boots.
const dialTimeout = 10 * time.Second

// Listener is a unix domain socket whose connections are forwarded to the
// application's server on a loopback TCP address.
type Listener struct {
	listener *net.UnixListener
	path     string
	file     fs.FileInfo
	server   string
	signals  chan os.Signal

	closing sync.Once
	closed  error
}

// Forward listens on the unix domain socket at path and forwards each
// connection to server, a TCP address such as 127.0.0.1:8000. Unless mode is
// zero, the socket gets mode's permissions.
//
// A socket left behind by a process that stopped without removing it is
// replaced. Forward fails, without removing anything, when another process
// listens on the socket or when something other than a socket is at path.
//
// The listener stops accepting connections when the process gets SIGINT or
// SIGTERM, as the server does, and removes the socket when it closes.
func Forward(path string, mode fs.FileMode, server string) (*Listener, error) {
	switch {
	case path == "":
		return nil, errors.New("the socket path is empty")
	case strings.HasPrefix(path, "@"):
		// Linux reads such a path as an abstract socket, which has no file
		// for permissions to protect.
		return nil, fmt.Errorf("the socket path %q starts with @, which names an abstract socket: use a file path, such as /run/app/server.sock", path)
	}
	// The socket is removed when the listener closes, which may be after
	// the process has changed directory.
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	if err := removeStale(path); err != nil {
		return nil, err
	}

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, bindError(path, err)
	}
	// Close would otherwise remove whatever is at the path, even a socket
	// that a newer process created in this one's place.
	listener.SetUnlinkOnClose(false)

	l := &Listener{listener: listener, path: absolute, server: server}
	if l.file, err = os.Lstat(absolute); err != nil {
		listener.Close()
		return nil, err
	}
	if mode != 0 {
		if err := os.Chmod(absolute, mode); err != nil {
			l.Close()
			return nil, fmt.Errorf("failed to set the permissions of %q: %w", path, err)
		}
	}

	l.signals = make(chan os.Signal, 1)
	signal.Notify(l.signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		if _, ok := <-l.signals; ok {
			l.Close()
		}
	}()
	go l.accept()

	return l, nil
}

// Path returns the socket's absolute path.
func (l *Listener) Path() string {
	return l.path
}

// Server returns the TCP address the listener forwards connections to.
func (l *Listener) Server() string {
	return l.server
}

// Close stops accepting connections and removes the socket, unless another
// process has already replaced it with its own. Connections already
// forwarded carry on until either side closes them. Closing a nil listener
// does nothing.
func (l *Listener) Close() error {
	if l == nil {
		return nil
	}

	l.closing.Do(func() {
		signal.Stop(l.signals)
		close(l.signals)
		l.closed = l.listener.Close()
		if current, err := os.Lstat(l.path); err == nil && os.SameFile(current, l.file) {
			_ = os.Remove(l.path)
		}
	})

	return l.closed
}

func (l *Listener) accept() {
	for {
		conn, err := l.listener.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Such as too many open files: wait for some to close.
			time.Sleep(50 * time.Millisecond)

			continue
		}
		go forward(conn, l.server)
	}
}

// forward copies a connection on the socket to the server and back.
func forward(client *net.UnixConn, server string) {
	defer client.Close()

	upstream, err := dial(server)
	if err != nil {
		slog.Warn("unix socket: failed to reach the server", "server", server, "error", err)

		return
	}
	defer upstream.Close()

	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		// Pass the end of a request or response on, so the other side
		// finishes rather than waits.
		if half, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(upstream, client)
	go pipe(client, upstream)
	<-done
	<-done
}

// dial connects to the server, waiting for it to start listening.
func dial(server string) (net.Conn, error) {
	deadline := time.Now().Add(dialTimeout)
	for {
		conn, err := net.DialTimeout("tcp", server, time.Second)
		if err == nil || time.Now().After(deadline) {
			return conn, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// removeStale removes the socket at path if no process listens on it, such
// as one a crashed server left behind.
func removeStale(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%q already exists and isn't a socket: %w", path, fs.ErrExist)
	}

	conn, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		conn.Close()
		return fmt.Errorf("another process is already listening on %q: %w", path, syscall.EADDRINUSE)
	case errors.Is(err, fs.ErrNotExist):
		// Something else removed it in the meantime.
		return nil
	case !errors.Is(err, syscall.ECONNREFUSED):
		// A process too busy to accept, or a socket this process may not
		// open, isn't known to be stale, so it stays.
		return fmt.Errorf("failed to check whether a process is listening on %q: %w", path, err)
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}

// bindError explains the usual reasons a socket can't be created at path.
func bindError(path string, err error) error {
	switch {
	case len(path) > maxPath && errors.Is(err, syscall.EINVAL):
		return fmt.Errorf("the socket path %q is %d bytes long, but socket paths are limited to %d: %w", path, len(path), maxPath, err)
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("the directory %q doesn't exist: %w", filepath.Dir(path), err)
	}

	return err
}
