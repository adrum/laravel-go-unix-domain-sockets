// Package unixsocket serves a Laravel for Go application on a unix domain
// socket, for a reverse proxy on the same machine such as nginx or Caddy.
//
// Set SERVER_SOCKET to the socket's path, and SERVER_SOCKET_MODE to its
// permissions in octal if the proxy runs as another user, then call Run in
// main in place of laravel.Run:
//
//	func main() {
//		unixsocket.Run(bootstrap.Options())
//	}
//
// When SERVER_SOCKET is unset, or the command isn't serve, Run does what
// laravel.Run does, so the application serves on SERVER_HOST and SERVER_PORT
// as usual.
//
// go.laravel.com v0.3.0 serves on TCP only, and the parts of its server that
// make serving correct, such as ticks and the graceful shutdown, aren't
// exported. So rather than serve the application itself, this package lets
// the framework serve on a free port on 127.0.0.1 and forwards each
// connection on the socket to it. The application sees every request come
// from 127.0.0.1, which Run trusts as a proxy, so the client's address comes
// from the X-Forwarded-For header the proxy sends.
package unixsocket

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/web"
)

// loopback is the address the forwarded connections come from.
const loopback = "127.0.0.1"

// Run builds the application from options and runs the command on the
// command line, as laravel.Run does. When the command serves the application
// and SERVER_SOCKET is set, the application serves on that unix domain
// socket instead of SERVER_HOST and SERVER_PORT, and trusts the forwarded
// headers of the proxy that connects to it.
//
// Run removes the socket when the server stops. If listening on the socket
// fails, Run prints why and exits with status 1.
func Run(options laravel.Options) {
	env := options.Env
	if env == nil {
		env = config.ReadEnv(config.Root())
	}

	listener, err := listen(os.Args[1:], env)
	if err != nil {
		exit(err)
	}
	if listener != nil {
		console.New(nil, os.Stdout, os.Stderr).Infof("Listening on `unix:%s`, which forwards to the server below.", listener.Path())
	}

	app, err := laravel.New(listener.Apply(options))
	if err == nil {
		err = app.Run(context.Background())
		_ = app.Close()
	}
	_ = listener.Close()
	if err != nil {
		exit(err)
	}
}

// Listen starts listening on SERVER_SOCKET when args, the command line
// without the program's name, serve the application: no command, or serve
// without --host or --port. It reads SERVER_SOCKET and SERVER_SOCKET_MODE
// from the process environment and the .env file, and returns nil when the
// application shouldn't serve on a socket.
//
// Pass the options to [Listener.Apply] before building the application, and
// close the listener when the application stops. [Run] does both.
func Listen(args []string) (*Listener, error) {
	return listen(args, config.ReadEnv(config.Root()))
}

func listen(args []string, env *config.Env) (*Listener, error) {
	path, ok := env.Lookup("SERVER_SOCKET")
	if !ok || !serving(args) {
		return nil, nil
	}

	var mode fs.FileMode
	if value, ok := env.Lookup("SERVER_SOCKET_MODE"); ok {
		var err error
		if mode, err = parseMode(value); err != nil {
			return nil, fmt.Errorf("SERVER_SOCKET_MODE is set to %q, which %w", value, err)
		}
	}

	port, err := freePort()
	if err != nil {
		return nil, err
	}

	return Forward(path, mode, net.JoinHostPort(loopback, port))
}

// Apply returns options that serve the application on the address the
// listener forwards to, and that trust the forwarded headers of the proxy
// connecting to the socket. On a nil listener, it returns options as they
// are.
//
// The changes run after the options' own Configure and Middleware, so an
// application that sets its own trusted proxies keeps them, with 127.0.0.1
// added.
func (l *Listener) Apply(options laravel.Options) laravel.Options {
	if l == nil {
		return options
	}

	host, port, _ := net.SplitHostPort(l.server)
	number, _ := strconv.Atoi(port)
	configure := options.Configure
	options.Configure = func(cfg *config.Config, env *config.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		cfg.Server.Host, cfg.Server.Port = host, number
	}

	middleware := options.Middleware
	options.Middleware = func(m *laravel.Middleware, cfg *config.Config) {
		if middleware != nil {
			middleware(m, cfg)
		}
		m.Proxies = trustLoopback(m.Proxies)
	}

	return options
}

// trustLoopback adds 127.0.0.1 to proxies unless they already trust it.
func trustLoopback(proxies []string) []string {
	address := netip.MustParseAddr(loopback)
	for _, proxy := range proxies {
		proxy = strings.TrimSpace(proxy)
		if proxy == "*" {
			return proxies
		}
		if network, err := netip.ParsePrefix(proxy); err == nil && network.Contains(address) {
			return proxies
		}
		if trusted, err := netip.ParseAddr(proxy); err == nil && trusted.Unmap() == address {
			return proxies
		}
	}

	return append(proxies, loopback)
}

// serving reports whether args run the serve command on the configured
// address: no command, or serve, without --host or --port. A command line
// that asks for help doesn't serve.
func serving(args []string) bool {
	command := false
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			if command {
				continue
			}
			if arg != "serve" {
				return false
			}
			command = true

			continue
		}

		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch name {
		case "host", "port", "h", "help":
			return false
		}
	}

	return true
}

// parseMode reads permissions in octal, such as 660, 0660 or 0o660.
func parseMode(value string) (fs.FileMode, error) {
	digits := strings.TrimPrefix(strings.TrimSpace(value), "0o")
	mode, err := strconv.ParseUint(digits, 8, 32)
	if err != nil || mode == 0 || mode > 0o777 {
		return 0, errors.New("isn't octal permissions, such as 660")
	}

	return fs.FileMode(mode), nil
}

// freePort returns a port on 127.0.0.1 that nothing listens on.
func freePort() (string, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort(loopback, "0"))
	if err != nil {
		return "", err
	}
	defer listener.Close()

	_, port, err := net.SplitHostPort(listener.Addr().String())

	return port, err
}

// exit prints err and ends the process, with the status laravel.Run would
// use.
func exit(err error) {
	code := 1
	if exit, ok := errors.AsType[*console.ExitError](err); ok {
		code, err = exit.Code, exit.Err
	}
	if err != nil {
		console.New(nil, os.Stdout, os.Stderr).Error(err.Error())
	}
	if panicked, ok := errors.AsType[*web.PanicError](err); ok {
		_, _ = os.Stderr.Write(panicked.Stack)
	}
	os.Exit(code)
}
