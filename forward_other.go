//go:build !unix

package unixsocket

import (
	"errors"
	"io/fs"
)

// Listener is a unix domain socket whose connections are forwarded to the
// application's server. This system has none.
type Listener struct {
	server string
}

// Forward fails: serving on a unix domain socket needs a Unix-like system.
func Forward(path string, mode fs.FileMode, server string) (*Listener, error) {
	return nil, errors.New("serving on a unix domain socket needs a Unix-like system, such as Linux or macOS")
}

// Path returns an empty path.
func (l *Listener) Path() string { return "" }

// Server returns the TCP address the listener forwards connections to.
func (l *Listener) Server() string { return l.server }

// Close does nothing.
func (l *Listener) Close() error { return nil }
