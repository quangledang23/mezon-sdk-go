package mezon

import "errors"

var (
	// ErrNotFound is returned when a cached entity cannot be found or fetched.
	ErrNotFound = errors.New("mezon: not found")
	// ErrSocketClosed is returned when sending on a closed socket.
	ErrSocketClosed = errors.New("mezon: socket connection has not been established yet")
	// ErrSendTimeout is returned when a socket request does not get a response in time.
	ErrSendTimeout = errors.New("mezon: timed out while waiting for a response")
	// ErrNotLoggedIn is returned by client-level API helpers used before Login.
	ErrNotLoggedIn = errors.New("mezon: client is not logged in")
	// ErrSocketUnauthorized is returned by DefaultSocket.Connect when the node
	// refuses the WebSocket upgrade with 401/403: it no longer accepts the
	// session token. The TCP transport cannot tell this apart from a dropped
	// connection.
	ErrSocketUnauthorized = errors.New("mezon: socket handshake rejected the session")
)
