// Package unixconn exchanges typed JSON and file descriptors over Unix sockets.
package unixconn

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"reflect"
	"time"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// Handler borrows the request files and transfers ownership of response files.
type Handler[Req, Resp any] func(ctx context.Context, peer Peer, req Req, reqFiles []*os.File) (Resp, []*os.File, error)

type Method[API, Req, Resp any] struct{ method string }

type MethodHandler[API any] struct {
	method  string
	handler Handler[json.RawMessage, json.RawMessage]
}

// Handler binds the typed handler to a method for use by Server.Run.
func (m Method[API, Req, Resp]) Handler(h Handler[Req, Resp]) MethodHandler[API] {
	return MethodHandler[API]{
		method: m.method,
		handler: func(ctx context.Context, peer Peer, raw json.RawMessage, reqFiles []*os.File) (json.RawMessage, []*os.File, error) {
			var req Req
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&req); err != nil {
				return nil, nil, fmt.Errorf("Decode(%s request): %w", m.method, err)
			}
			resp, respFiles, err := h(ctx, peer, req, reqFiles)
			if err != nil {
				return nil, respFiles, err
			}
			data, err := json.Marshal(resp)
			if err != nil {
				return nil, respFiles, fmt.Errorf("Marshal(%s response): %w", m.method, err)
			}
			return data, respFiles, nil
		},
	}
}

var registry = map[reflect.Type]map[string]struct{}{}

// Register declares a method name and its request and response types within API.
// Call Register during package initialization.
func Register[API, Req, Resp any](method string) Method[API, Req, Resp] {
	t := reflect.TypeFor[API]()
	if method == "" {
		panic(fmt.Errorf("empty method name for %v", t))
	}
	methods := registry[t]
	if methods == nil {
		methods = make(map[string]struct{})
		registry[t] = methods
	}
	if _, ok := methods[method]; ok {
		panic(fmt.Errorf("duplicate method %v.%q", t, method))
	}
	methods[method] = struct{}{}
	return Method[API, Req, Resp]{method: method}
}

// ServerAddr identifies a server for API.
type ServerAddr[API any] struct{ addr net.UnixAddr }

func PathAddr[API any](path utils.AbsPath) ServerAddr[API] {
	return ServerAddr[API]{addr: net.UnixAddr{Name: path.String(), Net: "unix"}}
}

type request[T any] struct {
	Method string
	Value  T
}

type reply[T any] struct {
	Value T
	Error utils.Option[string] `json:",omitzero"`
}

// Call opens a connection for one exchange. The caller retains the request
// files and takes ownership of the response files.
func (m Method[API, Req, Resp]) Call(ctx context.Context, addr ServerAddr[API], req Req, reqFiles []*os.File) (resp Resp, respFiles []*os.File, err error) {
	raw, err := (&net.Dialer{}).DialContext(ctx, addr.addr.Net, addr.addr.Name)
	if err != nil {
		return resp, nil, fmt.Errorf("DialContext(%s): %w", addr.addr.Name, err)
	}
	defer raw.Close()
	conn := raw.(*net.UnixConn)
	err = withConn(ctx, conn, func(ctx context.Context) error {
		if err := send(conn, request[Req]{Method: m.method, Value: req}, reqFiles); err != nil {
			return err
		}
		result, files, err := receive[reply[json.RawMessage]](conn)
		if err != nil {
			return err
		}
		if message, ok := result.Error.Get(); ok {
			closeFiles(files)
			return errors.New(message)
		}
		decoder := json.NewDecoder(bytes.NewReader(result.Value))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&resp); err != nil {
			closeFiles(files)
			return fmt.Errorf("Decode(%s response): %w", m.method, err)
		}
		respFiles = files
		return nil
	})
	return resp, respFiles, err
}

type Server[API any] struct {
	l    *net.UnixListener
	addr ServerAddr[API]
}

func (server *Server[API]) Addr() ServerAddr[API] { return server.addr }

// File duplicates the listener for inheritance. The caller owns the returned file.
func (server *Server[API]) File() (*os.File, error) {
	file, err := server.l.File()
	if err != nil {
		return nil, fmt.Errorf("File(listener %s): %w", server.l.Addr(), err)
	}
	return file, nil
}

// Run serves concurrent requests until ctx is canceled and waits for active handlers.
func (server *Server[API]) Run(ctx context.Context, handlers ...MethodHandler[API]) error {
	byMethod, err := collectHandlers(handlers)
	if err != nil {
		return err
	}
	owner, err := listenerOwner(server.l, server.addr.addr)
	if err != nil {
		return err
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			<-ctx.Done()
			_ = server.l.Close()
			return nil
		})
		for {
			conn, err := server.l.AcceptUnix()
			if err != nil {
				if ctx.Err() != nil && errors.Is(err, net.ErrClosed) {
					return nil
				}
				return fmt.Errorf("AcceptUnix(%s): %w", server.l.Addr(), err)
			}
			s.SpawnBg(func() error {
				defer conn.Close()
				err := withConn(ctx, conn, func(ctx context.Context) error {
					if uid, ok := owner.Get(); ok {
						if err := (Peer{conn: conn}).verifyUID(uid); err != nil {
							return err
						}
					}
					return serve(ctx, conn, byMethod)
				})
				if err != nil && ctx.Err() == nil {
					log.Printf("unix socket request at %s failed: %v", server.l.Addr(), err)
				}
				return nil
			})
		}
	})
}

func collectHandlers[API any](handlers []MethodHandler[API]) (map[string]MethodHandler[API], error) {
	t := reflect.TypeFor[API]()
	methods := registry[t]
	byMethod := make(map[string]MethodHandler[API], len(handlers))
	for _, h := range handlers {
		if _, ok := methods[h.method]; !ok || h.handler == nil {
			return nil, fmt.Errorf("invalid handler for %v.%q", t, h.method)
		}
		if _, ok := byMethod[h.method]; ok {
			return nil, fmt.Errorf("duplicate handler for %v.%q", t, h.method)
		}
		byMethod[h.method] = h
	}
	for method := range methods {
		if _, ok := byMethod[method]; !ok {
			return nil, fmt.Errorf("missing handler for %v.%q", t, method)
		}
	}
	return byMethod, nil
}

func serve[API any](ctx context.Context, conn *net.UnixConn, handlers map[string]MethodHandler[API]) error {
	req, reqFiles, err := receive[request[json.RawMessage]](conn)
	if err != nil {
		return err
	}
	defer closeFiles(reqFiles)

	handler, ok := handlers[req.Method]
	if !ok {
		return send(conn, reply[json.RawMessage]{Error: utils.Some(fmt.Sprintf("unknown method %q", req.Method))}, nil)
	}
	resp, respFiles, err := handler.handler(ctx, Peer{conn: conn}, req.Value, reqFiles)
	defer closeFiles(respFiles)
	if err != nil {
		return errors.Join(err, send(conn, reply[json.RawMessage]{Error: utils.Some(err.Error())}, nil))
	}
	return send(conn, reply[json.RawMessage]{Value: resp}, respFiles)
}

// WithServer opens a pathname listener, or a temporary abstract listener when
// path is unset. Its address and listener are valid during f.
func WithServer[API any](path utils.Option[utils.AbsPath], f func(*Server[API]) error) error {
	address := net.UnixAddr{Name: "@qwen-box-" + rand.Text(), Net: "unix"}
	if path, ok := path.Get(); ok {
		address.Name = path.String()
	}
	listener, err := net.ListenUnix("unix", &address)
	if err != nil {
		return fmt.Errorf("ListenUnix(%s): %w", address.Name, err)
	}
	defer listener.Close()
	return f(&Server[API]{l: listener, addr: ServerAddr[API]{addr: address}})
}

// WithServerFromFD takes ownership of an inherited Unix stream listener FD.
// The server and its address are valid during f.
func WithServerFromFD[API any](fd int, f func(*Server[API]) error) error {
	if fd < 0 || fd > 1<<31-1 {
		return fmt.Errorf("invalid listener FD %d", fd)
	}
	listening, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	if err != nil || listening != 1 {
		unix.Close(fd)
		if err != nil {
			return fmt.Errorf("GetsockoptInt(SO_ACCEPTCONN): %w", err)
		}
		return errors.New("server socket must already be listening")
	}
	file := os.NewFile(uintptr(fd), "inherited Unix stream listener")
	raw, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return fmt.Errorf("FileListener(unix stream server): %w", err)
	}
	defer raw.Close()
	listener, ok := raw.(*net.UnixListener)
	address, unixAddress := raw.Addr().(*net.UnixAddr)
	if !ok || !unixAddress || address.Net != "unix" {
		return errors.New("server requires a Unix stream listener")
	}
	return f(&Server[API]{l: listener, addr: ServerAddr[API]{addr: *address}})
}

// withConn interrupts I/O when the caller's context is canceled.
func withConn(ctx context.Context, conn *net.UnixConn, f func(context.Context) error) error {
	return scope.Run(ctx, func(operationCtx context.Context, s scope.Scope) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.SpawnBg(func() error {
			<-operationCtx.Done()
			if ctx.Err() != nil {
				_ = conn.SetDeadline(time.Now())
			}
			return nil
		})
		err := f(operationCtx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	})
}
