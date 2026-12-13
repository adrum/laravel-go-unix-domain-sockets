//go:build unix

package unixsocket

import (
	"context"
	"net"
	"slices"
	"strconv"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestTheApplicationServesOnTheSocket(t *testing.T) {
	path := socketPath(t)
	listener, err := listen(nil, config.NewEnv(map[string]string{
		"SERVER_SOCKET":      path,
		"SERVER_SOCKET_MODE": "0660",
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	app := newApp(t, listener.Apply(options(nil)))

	server := app.Config().Server
	if got := net.JoinHostPort(server.Host, strconv.Itoa(server.Port)); got != listener.Server() {
		t.Fatalf("the server listens on %s, want %s", got, listener.Server())
	}
	serve(t, app)

	// The proxy's X-Forwarded-For names the client.
	if got := get(t, path, "203.0.113.7"); got != "203.0.113.7" {
		t.Fatalf("the application saw the client as %q, want 203.0.113.7", got)
	}
	if got := get(t, path, ""); got != "127.0.0.1" {
		t.Fatalf("without X-Forwarded-For, the application saw %q, want 127.0.0.1", got)
	}
}

func TestTheApplicationKeepsItsOwnSettings(t *testing.T) {
	path := socketPath(t)
	listener, err := listen([]string{"serve"}, config.NewEnv(map[string]string{"SERVER_SOCKET": path}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	configured := false
	opts := options(func(m *laravel.Middleware, _ *config.Config) {
		m.Proxies = []string{"10.0.0.0/8"}
	})
	opts.Configure = func(cfg *config.Config, _ *config.Env) {
		configured = true
		cfg.App.Name = "Bookings"
	}

	app := newApp(t, listener.Apply(opts))
	if !configured || app.Config().App.Name != "Bookings" {
		t.Fatal("the application's own Configure didn't run")
	}
	serve(t, app)

	// 10.0.0.2 is a proxy the application trusts, so the client is the
	// address before it.
	if got := get(t, path, "203.0.113.7, 10.0.0.2"); got != "203.0.113.7" {
		t.Fatalf("the application saw the client as %q, want 203.0.113.7", got)
	}
}

func TestWithoutAProxyTheApplicationDoesntTrustTheHeader(t *testing.T) {
	path := socketPath(t)
	listener, err := listen(nil, config.NewEnv(map[string]string{"SERVER_SOCKET": path}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	// Applied to the server's address only, as an application that skips
	// Apply's trusted proxy would be.
	opts := options(nil)
	host, port, _ := net.SplitHostPort(listener.Server())
	opts.Configure = func(cfg *config.Config, _ *config.Env) {
		cfg.Server.Host = host
		cfg.Server.Port, _ = strconv.Atoi(port)
	}
	serve(t, newApp(t, opts))

	if got := get(t, path, "203.0.113.7"); got != "127.0.0.1" {
		t.Fatalf("the application saw the client as %q, want 127.0.0.1", got)
	}
}

func TestWithoutASocketTheApplicationServesOnTCP(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset": {},
		"empty": {"SERVER_SOCKET": ""},
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := listen(nil, config.NewEnv(env))
			if err != nil || listener != nil {
				t.Fatalf("listen() = %v, %v, want nil, nil", listener, err)
			}

			opts := options(nil)
			applied := listener.Apply(opts)
			if applied.Configure != nil || applied.Middleware != nil {
				t.Fatal("Apply changed the options without a listener")
			}
			if err := listener.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOnlyServingListensOnTheSocket(t *testing.T) {
	for _, args := range [][]string{
		{"migrate"},
		{"queue:work"},
		{"serve", "--port", "9000"},
		{"serve", "--host=0.0.0.0"},
		{"serve", "--help"},
		{"-v", "route:list"},
	} {
		path := socketPath(t)
		listener, err := listen(args, config.NewEnv(map[string]string{"SERVER_SOCKET": path}))
		if err != nil || listener != nil {
			t.Fatalf("listen(%q) = %v, %v, want nil, nil", args, listener, err)
		}
	}
}

func TestABadModeStopsListening(t *testing.T) {
	path := socketPath(t)
	_, err := listen(nil, config.NewEnv(map[string]string{"SERVER_SOCKET": path, "SERVER_SOCKET_MODE": "rw-rw----"}))
	if err == nil {
		t.Fatal("listen() accepted SERVER_SOCKET_MODE=rw-rw----")
	}
}

func TestServing(t *testing.T) {
	for _, test := range []struct {
		args []string
		want bool
	}{
		{nil, true},
		{[]string{"serve"}, true},
		{[]string{"-v"}, true},
		{[]string{"serve", "-vv"}, true},
		{[]string{"--quiet", "serve"}, true},
		{[]string{"serve", "--port", "9000"}, false},
		{[]string{"serve", "--port=9000"}, false},
		{[]string{"serve", "-host", "0.0.0.0"}, false},
		{[]string{"serve", "-h"}, false},
		{[]string{"help", "serve"}, false},
		{[]string{"migrate"}, false},
		{[]string{"schedule:work"}, false},
	} {
		if got := serving(test.args); got != test.want {
			t.Errorf("serving(%q) = %v, want %v", test.args, got, test.want)
		}
	}
}

func TestParseMode(t *testing.T) {
	for value, want := range map[string]int{"660": 0o660, "0660": 0o660, "0o600": 0o600, " 777 ": 0o777} {
		mode, err := parseMode(value)
		if err != nil || int(mode) != want {
			t.Errorf("parseMode(%q) = %o, %v, want %o", value, mode, err, want)
		}
	}
	for _, value := range []string{"", "0", "1000", "rw", "9", "-660"} {
		if _, err := parseMode(value); err == nil {
			t.Errorf("parseMode(%q) accepted it", value)
		}
	}
}

func TestTrustLoopback(t *testing.T) {
	for _, test := range []struct {
		proxies, want []string
	}{
		{nil, []string{"127.0.0.1"}},
		{[]string{"10.0.0.0/8"}, []string{"10.0.0.0/8", "127.0.0.1"}},
		{[]string{"127.0.0.1"}, []string{"127.0.0.1"}},
		{[]string{"127.0.0.0/8"}, []string{"127.0.0.0/8"}},
		{[]string{"::ffff:127.0.0.1"}, []string{"::ffff:127.0.0.1"}},
		{[]string{"*"}, []string{"*"}},
	} {
		if got := trustLoopback(slices.Clone(test.proxies)); !slices.Equal(got, test.want) {
			t.Errorf("trustLoopback(%q) = %q, want %q", test.proxies, got, test.want)
		}
	}
}

// options is an application with a route that answers with the client's
// address.
func options(middleware func(m *laravel.Middleware, cfg *config.Config)) laravel.Options {
	return laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				route.Get("/", func(r *web.Request) *web.Response { return web.Text(r.IP()) })
			},
		},
		Middleware: middleware,
	}
}

func newApp(t *testing.T, options laravel.Options) *laravel.App {
	t.Helper()
	app, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	return app
}

// serve serves app on its configured address until the test ends.
func serve(t *testing.T, app *laravel.App) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	server := app.Config().Server
	go func() {
		defer close(served)
		_ = app.Serve(ctx, net.JoinHostPort(server.Host, strconv.Itoa(server.Port)))
	}()
	t.Cleanup(func() {
		cancel()
		<-served
	})
}
