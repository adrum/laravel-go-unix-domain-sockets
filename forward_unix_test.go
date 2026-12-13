//go:build unix

package unixsocket

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestForwardsRequestsToTheServer(t *testing.T) {
	server := serveTCP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		_, _ = io.WriteString(w, host+" "+r.Header.Get("X-Forwarded-For"))
	}))
	path := socketPath(t)
	listener := forwardTo(t, path, 0, server)

	if got := listener.Path(); got != path {
		t.Fatalf("Path() = %q, want %q", got, path)
	}
	if got := listener.Server(); got != server {
		t.Fatalf("Server() = %q, want %q", got, server)
	}

	// The server sees the forwarder's loopback address, and the header the
	// proxy sent comes through untouched.
	if got, want := get(t, path, "203.0.113.7"), "127.0.0.1 203.0.113.7"; got != want {
		t.Fatalf("server saw %q, want %q", got, want)
	}
}

func TestForwardsLongResponsesAndBodies(t *testing.T) {
	server := serveTCP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	path := socketPath(t)
	forwardTo(t, path, 0, server)

	body := strings.Repeat("laravel ", 1<<17)
	res, err := client(path).Post("http://app.test/", "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	echoed, _ := io.ReadAll(res.Body)
	if string(echoed) != body {
		t.Fatalf("echoed %d bytes, want %d", len(echoed), len(body))
	}
}

func TestWaitsForTheServerToStart(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := tcp.Addr().String()
	tcp.Close()

	path := socketPath(t)
	forwardTo(t, path, 0, server)

	go func() {
		time.Sleep(300 * time.Millisecond)
		tcp, err := net.Listen("tcp", server)
		if err != nil {
			return
		}
		s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "booted")
		})}
		t.Cleanup(func() { _ = s.Close() })
		_ = s.Serve(tcp)
	}()

	if got := get(t, path, ""); got != "booted" {
		t.Fatalf("got %q, want booted", got)
	}
}

func TestModeSetsTheSocketsPermissions(t *testing.T) {
	path := socketPath(t)
	forwardTo(t, path, 0o660, "127.0.0.1:1")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		t.Fatalf("%s is %v, want a socket", path, info.Mode())
	}
	if mode := info.Mode().Perm(); mode != 0o660 {
		t.Fatalf("socket mode is %o, want 660", mode)
	}
}

func TestReplacesAStaleSocket(t *testing.T) {
	path := socketPath(t)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	// As a process that crashed would, leave the socket behind.
	stale.SetUnlinkOnClose(false)
	stale.Close()

	server := serveTCP(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "fresh")
	}))
	forwardTo(t, path, 0, server)

	if got := get(t, path, ""); got != "fresh" {
		t.Fatalf("got %q, want fresh", got)
	}
}

func TestRefusesASocketInUse(t *testing.T) {
	path := socketPath(t)
	live, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	_, err = Forward(path, 0, "127.0.0.1:1")
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("Forward() error = %v, want EADDRINUSE", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the live socket is gone: %v", err)
	}
}

func TestRefusesAPathThatIsntASocket(t *testing.T) {
	path := socketPath(t)
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Forward(path, 0, "127.0.0.1:1")
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Forward() error = %v, want ErrExist", err)
	}
	if contents, _ := os.ReadFile(path); string(contents) != "keep me" {
		t.Fatalf("the file was changed to %q", contents)
	}
}

func TestRefusesBadPaths(t *testing.T) {
	long := filepath.Join(shortTempDir(t), strings.Repeat("s", 120)+".sock")
	missing := filepath.Join(shortTempDir(t), "missing", "app.sock")

	for name, test := range map[string]struct{ path, message string }{
		"empty":    {"", "empty"},
		"abstract": {"@app", "abstract"},
		"too long": {long, "limited to"},
		"missing":  {missing, "doesn't exist"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Forward(test.path, 0, "127.0.0.1:1")
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("Forward(%q) error = %v, want one mentioning %q", test.path, err, test.message)
			}
		})
	}
}

func TestCloseRemovesTheSocket(t *testing.T) {
	path := socketPath(t)
	listener, err := Forward(path, 0, "127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}

	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the socket is still there: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("closing again: %v", err)
	}
}

func TestCloseKeepsASocketThatReplacedIt(t *testing.T) {
	path := socketPath(t)
	listener, err := Forward(path, 0, "127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}

	// A newer process took the path over, as a restart that didn't wait
	// would.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	newer, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close()

	_ = listener.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the newer socket is gone: %v", err)
	}
}

func TestATerminationSignalClosesTheSocket(t *testing.T) {
	path := socketPath(t)
	listener := forwardTo(t, path, 0, "127.0.0.1:1")

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the socket is still there after SIGTERM")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := net.Dial("unix", path); err == nil {
		t.Fatal("the socket still accepts connections")
	}
	_ = listener.Close()
}

// forwardTo forwards the socket at path to server until the test ends.
func forwardTo(t *testing.T, path string, mode fs.FileMode, server string) *Listener {
	t.Helper()
	listener, err := Forward(path, mode, server)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	return listener
}

// serveTCP serves handler on a loopback port until the test ends.
func serveTCP(t *testing.T, handler http.Handler) string {
	t.Helper()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(tcp) }()
	t.Cleanup(func() { _ = server.Close() })

	return tcp.Addr().String()
}

// client makes requests over the socket at path.
func client(path string) *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", path)
			},
		},
	}
}

// get requests / over the socket at path, as a proxy that sends
// forwardedFor in X-Forwarded-For would, and returns the response's body.
func get(t *testing.T, path, forwardedFor string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://app.test/", nil)
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	res, err := client(path).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)

	return string(body)
}

// socketPath is a path for a socket in a new temporary directory.
func socketPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(shortTempDir(t), "app.sock")
}

// shortTempDir is a temporary directory short enough for a socket path, which
// macOS limits to 104 bytes. t.TempDir's paths are often longer.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	return dir
}
