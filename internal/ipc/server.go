package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"syscall"
	"time"
)

var (
	// ErrSocketInUse means another daemon is already listening on the socket.
	ErrSocketInUse = errors.New("ipc socket already in use")
	// ErrUnsafeSocketPath means the socket path points at a non-socket file.
	ErrUnsafeSocketPath = errors.New("ipc socket path is not a socket")
)

// Handler dispatches one validated request. Result must be valid JSON and must
// fit MaxResultBytes. Returning an RPCError exposes its safe code and message.
type Handler interface {
	Handle(context.Context, Request) (jsonResult []byte, rpcErr *RPCError)
}

// HandlerFunc adapts a function into a Handler.
type HandlerFunc func(context.Context, Request) ([]byte, *RPCError)

// Handle implements Handler.
func (f HandlerFunc) Handle(ctx context.Context, req Request) ([]byte, *RPCError) {
	return f(ctx, req)
}

// MethodHandler handles the concrete params for one named method.
type MethodHandler func(context.Context, json.RawMessage) ([]byte, *RPCError)

// Router is the small explicit method registry used by daemon wiring. Unknown
// methods are rejected without invoking application code.
type Router struct {
	Methods map[string]MethodHandler
}

// Handle implements Handler.
func (r Router) Handle(ctx context.Context, req Request) ([]byte, *RPCError) {
	handler := r.Methods[req.Method]
	if handler == nil {
		return nil, &RPCError{Code: "unknown_method", Message: "unknown method"}
	}
	return handler(ctx, req.Params)
}

// Server exposes one-request-per-connection RPC over the daemon's local
// endpoint (a Unix-domain socket or a Windows named pipe). Each connection
// owns its response write, so independent calls can dispatch concurrently.
type Server struct {
	SocketPath string
	Handler    Handler
	// IdleTimeout bounds reading one request and writing its response on an
	// accepted connection. Zero uses DefaultConnIdleTimeout.
	IdleTimeout time.Duration

	// cleanup removes the endpoint this server created; it is set by Listen and
	// invoked by Serve on exit. It is a no-op transport where nothing persists.
	cleanup func() error
}

// Listen creates the daemon's local endpoint with owner-only permissions,
// delegating the platform specifics (Unix-domain socket or Windows named pipe)
// to listenSocket. A stale endpoint is reclaimed only when no daemon answers.
func (s *Server) Listen() (net.Listener, error) {
	if s.SocketPath == "" {
		return nil, fmt.Errorf("ipc socket path is required")
	}
	if s.Handler == nil {
		return nil, fmt.Errorf("ipc handler is required")
	}
	listener, cleanup, err := listenSocket(s.SocketPath)
	if err != nil {
		return nil, err
	}
	s.cleanup = cleanup
	return listener, nil
}

// Serve listens until ctx is cancelled. It removes only the endpoint that it
// created when it exits.
func (s *Server) Serve(ctx context.Context) error {
	listener, err := s.Listen()
	if err != nil {
		return err
	}
	if s.cleanup != nil {
		defer func() { _ = s.cleanup() }()
	}
	return s.ServeListener(ctx, listener)
}

// ServeListener serves an already-created listener, which makes deterministic
// tests possible without opening a filesystem socket. Whatever the reason it
// returns (cancellation, a closed listener, a permanent accept error), it has
// already closed the listener and every active connection, and has waited for
// their handlers.
func (s *Server) ServeListener(ctx context.Context, listener net.Listener) error {
	if s.Handler == nil {
		return fmt.Errorf("ipc handler is required")
	}
	var conns sync.WaitGroup
	var connMu sync.Mutex
	active := make(map[net.Conn]struct{})
	closeAll := func() {
		_ = listener.Close()
		connMu.Lock()
		defer connMu.Unlock()
		for conn := range active {
			_ = conn.Close()
		}
	}
	// Cancellation must unblock a blocked Accept, so it closes everything from
	// its own goroutine. The return path below closes everything again
	// synchronously instead of trusting that goroutine to have run: closeAll
	// is idempotent and safe to run concurrently with itself.
	stopWatch := context.AfterFunc(ctx, closeAll)
	// Accept can fail while the parent context is still live. Closing a
	// connection alone cannot wake a handler waiting on its context.
	handlerCtx, cancelHandlers := context.WithCancel(ctx)
	defer func() {
		stopWatch()
		cancelHandlers()
		closeAll()
		conns.Wait()
	}()

	var tempDelay time.Duration
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if transientAcceptError(err) {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else {
					tempDelay *= 2
					if maxDelay := time.Second; tempDelay > maxDelay {
						tempDelay = maxDelay
					}
				}
				timer := time.NewTimer(tempDelay)
				select {
				case <-ctx.Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return nil
				case <-timer.C:
					continue
				}
			}
			return fmt.Errorf("accept ipc connection: %w", err)
		}
		tempDelay = 0
		connMu.Lock()
		if ctx.Err() != nil {
			connMu.Unlock()
			_ = conn.Close()
			return nil
		}
		active[conn] = struct{}{}
		connMu.Unlock()
		conns.Add(1)
		go func(conn net.Conn) {
			defer conns.Done()
			defer func() { _ = conn.Close() }()
			defer func() {
				connMu.Lock()
				delete(active, conn)
				connMu.Unlock()
			}()
			s.serveConn(handlerCtx, conn)
		}(conn)
	}
}

func transientAcceptError(err error) bool {
	if errors.Is(err, syscall.EMFILE) ||
		errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (s *Server) serveConn(ctx context.Context, conn net.Conn) {
	timeout := s.IdleTimeout
	if timeout <= 0 {
		timeout = DefaultConnIdleTimeout
	}
	// Framing relies on EOF after CloseWrite, so a half-open peer that opens
	// the socket and sends a partial frame (or nothing) without closing would
	// otherwise block this goroutine and hold its fd until daemon shutdown.
	// Bound the request read so such a client is reaped instead.
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	req, err := DecodeRequest(conn)
	if err != nil {
		// A local client that sends a malformed or partial frame is otherwise
		// invisible: the connection just closes. Log it so a broken CLI, a
		// stale native host, or a half-open probe can be diagnosed. A peer that
		// closed without sending anything is not one of those: it is the
		// autostart liveness probe (daemon.probeSocket) or a client that gave
		// up before writing, and every CLI invocation produces one. Logging it
		// buried real decode failures under thousands of identical lines.
		if !errors.Is(err, net.ErrClosed) && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrEmptyMessage) {
			log.Printf("ipc: decode request: %v", err)
		}
		return
	}
	// One request-scoped context per connection. Server shutdown cancels it
	// through the parent; a peer that goes away mid-request cancels it
	// through the disconnect watcher (the client closes its connection on
	// cancellation). Handlers that honor their context therefore stop
	// mutating state once nobody waits for their result. Work that must
	// durably outlive the caller belongs in an explicit detached method,
	// not behind a silently ignored cancellation. Where the platform offers
	// no passive disconnect signal the watcher is a no-op and handlers keep
	// the server context.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go watchConnClose(reqCtx, conn, cancel)
	result, rpcErr := s.Handler.Handle(reqCtx, req)

	res := Response{Protocol: ProtocolVersion, ID: req.ID}
	if rpcErr != nil {
		res.Error = &Error{Code: rpcErr.Code, Message: rpcErr.Message, Detail: rpcErr.Detail}
	} else if len(result) == 0 || !validJSON(result) {
		res.Error = &Error{Code: "internal", Message: "handler returned an invalid result"}
	} else {
		res.Result = result
	}
	data, err := encodeResponse(res)
	if err != nil {
		fallback := Response{Protocol: ProtocolVersion, ID: req.ID, Error: &Error{Code: "result_too_large", Message: "result exceeds transport limit"}}
		data, err = encodeResponse(fallback)
		if err != nil {
			return
		}
	}
	// Bound the response write so a client that never reads cannot stall this
	// goroutine indefinitely.
	_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(data); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("ipc: write response: %v", err)
	}
}

func validJSON(raw []byte) bool {
	return len(raw) <= MaxResultBytes && rejectDuplicateKeys(raw) == nil && json.Valid(raw)
}
