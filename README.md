# Unix domain sockets for Laravel for Go

Serve a [Laravel for Go](https://go.laravel.com) application on a unix domain socket instead of a TCP port, with one line in `main`.

## Why

When a reverse proxy such as nginx or Caddy runs on the same machine as the application, a unix domain socket is a better link between them than a port on `127.0.0.1`:

- **No ports to hand out.** Each application gets a file path, such as `/run/example-app/server.sock`, so several applications on one machine never fight over port numbers.
- **File permissions decide who connects.** Only users the socket's permissions allow can reach the application. Nothing on the network can, even by mistake.
- **Less overhead.** A socket skips the TCP stack.

Laravel for Go v0.3.0 serves on TCP only. This package adds the socket without changing how the framework serves.

## Install

```shell
go get github.com/adrum/laravel-go-unix-domain-sockets
```

In `main.go`, call `unixsocket.Run` in place of `laravel.Run`:

```go
package main

import (
	unixsocket "github.com/adrum/laravel-go-unix-domain-sockets"

	"app/bootstrap"
)

func main() {
	unixsocket.Run(bootstrap.Options())
}
```

That's all. With `SERVER_SOCKET` unset, `unixsocket.Run` does exactly what `laravel.Run` does, so the same binary serves on TCP in development and on a socket in production.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `SERVER_SOCKET` | unset | The socket's path, such as `/run/example-app/server.sock`. Unset or empty, the application serves on `SERVER_HOST` and `SERVER_PORT` as usual. |
| `SERVER_SOCKET_MODE` | unset | The socket's permissions in octal, such as `660`, `0660` or `0o660`. Unset, the process's umask decides, which usually leaves only the application's own user able to connect. |

Both are read from the process environment and the `.env` file, the process environment first, as the framework reads its own variables. An application that passes its own `Options.Env` has them read from there.

```dotenv
SERVER_SOCKET=/run/example-app/server.sock
SERVER_SOCKET_MODE=660
```

The socket is used when the command serves the application: no command, or `serve`. `serve --host` and `serve --port` still listen where they're told, and every other command, such as `migrate` or `queue:work`, never touches the socket.

When the server starts, it prints the socket next to the framework's usual line:

```text
Listening on `unix:/run/example-app/server.sock`, which forwards to the server below.
Server running at `http://127.0.0.1:52817`. Press Ctrl+C to stop.
```

## How it works

Laravel for Go v0.3.0 listens on TCP only, and what makes its server correct, such as ticks, `SERVER_MAX_CONNECTIONS` and the graceful shutdown that gives requests `SERVER_SHUTDOWN_TIMEOUT` to finish, isn't exported. Rather than serve the application itself and lose those, the package:

1. Picks a free port on `127.0.0.1` and points the framework's server at it through `Options.Configure`.
2. Listens on `SERVER_SOCKET` and copies each connection to that port and back, byte for byte, so streaming responses, uploads and keep-alive work as they do over TCP.
3. Trusts `127.0.0.1` as a proxy through `Options.Middleware`, so the client's address comes from the proxy's `X-Forwarded-For` header (see below).

The socket's life follows the server's:

- **Stale sockets.** A socket left behind by a process that crashed is replaced on start. A socket another process still listens on is left alone, and the application stops with an error, so a second copy can't take over a running one. Neither is a path that isn't a socket: the application refuses to start rather than delete a file.
- **Startup.** The socket listens before the application finishes booting. A connection that arrives in the meantime waits up to 10 seconds for the server.
- **Shutdown.** On `SIGINT` or `SIGTERM`, the socket stops accepting new connections and is removed while the server finishes the requests in progress. When the application exits, the socket is removed too, unless a newer process has already replaced it with its own.

## The proxy

### nginx

```nginx
upstream example_app {
    server unix:/run/example-app/server.sock;
    keepalive 16;
}

server {
    listen 443 ssl;
    server_name example.com;

    location / {
        proxy_pass http://example_app;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
    }
}
```

### Caddy

```caddyfile
example.com {
	reverse_proxy unix//run/example-app/server.sock
}
```

Caddy sends `X-Forwarded-For`, `X-Forwarded-Proto` and `X-Forwarded-Host` on its own.

## Trusted proxies and X-Forwarded-For

Every request reaches the application from `127.0.0.1`, the address the socket forwards from. Laravel for Go trusts no proxies by default, so without help, `r.IP()` would be `127.0.0.1` for every visitor and HTTPS requests would look like HTTP.

`unixsocket.Run` adds `127.0.0.1` to `Middleware.Proxies`. It runs after the application's own `Options.Middleware`, so:

- An application that trusts no proxies trusts `127.0.0.1`.
- An application that trusts others, such as `10.0.0.0/8` for a load balancer in front of nginx, keeps them and trusts `127.0.0.1` as well. The client is then the last address in `X-Forwarded-For` that isn't a trusted proxy.
- An application that already trusts `127.0.0.1`, a network that contains it, or `*` is left as it is.

With `X-Forwarded-For` trusted, the framework also believes `X-Forwarded-Proto` and `X-Forwarded-Host`, so `r.IsSecure()` and generated URLs follow what the visitor used.

The headers are trusted from whatever connects to the socket, so let only the proxy connect: that's what `SERVER_SOCKET_MODE` and the socket directory's permissions are for. The framework's server also listens on its loopback port, which any process on the machine can reach, as it could reach a server on `SERVER_PORT`. On a machine shared with users you don't trust, keep that in mind.

Nothing changes when `SERVER_SOCKET` is unset: the trusted proxies stay as the application sets them.

## Permissions

A client needs write permission on the socket to connect, and search (`x`) permission on every directory above it. When the proxy runs as another user, such as `www-data` for nginx or `caddy` for Caddy, put both users in one group and let the group connect:

```shell
sudo install -d -o example-app -g www-data -m 750 /run/example-app
```

```dotenv
SERVER_SOCKET=/run/example-app/server.sock
SERVER_SOCKET_MODE=660
```

Under systemd, `RuntimeDirectory=` creates the directory on each start, since `/run` is emptied on boot:

```ini
[Service]
User=example-app
Group=www-data
RuntimeDirectory=example-app
RuntimeDirectoryMode=0750
Environment=SERVER_SOCKET=/run/example-app/server.sock
Environment=SERVER_SOCKET_MODE=660
ExecStart=/srv/example-app/app
```

## A custom main

`unixsocket.Run` builds the application as `laravel.Run` does. A `main` that builds the application itself can do the same in three steps:

```go
listener, err := unixsocket.Listen(os.Args[1:]) // nil when the command doesn't serve on a socket
if err != nil {
	log.Fatal(err)
}
defer listener.Close() // nil-safe; removes the socket

app, err := laravel.New(listener.Apply(bootstrap.Options())) // nil-safe
```

`unixsocket.Forward(path, mode, address)` is the forwarder on its own, for any TCP server.

## Testing

The package's tests serve on a temporary socket and check that requests reach the server over it, including large bodies; that the socket gets `SERVER_SOCKET_MODE`; that a stale socket is replaced while a live one or a regular file is refused; that the socket is removed on close and on `SIGTERM`, but not when another process replaced it; that a real Laravel for Go application sees the client from `X-Forwarded-For` while keeping its own trusted proxies; and that without `SERVER_SOCKET`, or for any other command, nothing changes.

```shell
go test -race ./...
```

To check a running application by hand:

```shell
curl --unix-socket /run/example-app/server.sock -H 'X-Forwarded-For: 203.0.113.7' http://localhost/
```

## Platforms

Unix-like systems only: Linux, macOS and the BSDs. The package builds everywhere, and on other systems `unixsocket.Run` is `laravel.Run` until `SERVER_SOCKET` is set, when it stops with an error.

- A socket path is limited to 103 bytes, which macOS's long temporary directories can exceed. Prefer a short path such as `/run/example-app/server.sock`.
- Paths starting with `@`, which Linux reads as abstract sockets, are refused: they have no file for permissions to protect.

## Versions

The minor version follows the Laravel for Go minor it supports: v0.3 is for go.laravel.com v0.3.

The variables are named `SERVER_SOCKET` and `SERVER_SOCKET_MODE`, the names Laravel for Go uses for its own socket support in development. Once the framework version you use serves on a socket itself, replace `unixsocket.Run` with `laravel.Run` and keep your configuration.

## License

MIT. See [LICENSE](LICENSE).
