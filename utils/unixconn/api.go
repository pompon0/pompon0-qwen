package unixconn

import (
	"context"
	"reflect"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"log"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/scope"
)

type Handler[Req,Resp any] func(ctx context.Context, peer Peer, req Req, reqFiles []*os.File) (Resp, []*os.File, error)
 
type Method[API,Req,Resp any] struct { method string }

type MethodHandler[API any] struct {
	method string
	handler Handler[[]byte,[]byte]
}

func (m Method[API,Req,Resp]) Handler(h Handler[Req,Resp]) MethodHandler[API] {
	return MethodHandler[API] {
		method: m.method,
		handler: func(ctx context.Context, peer Peer, reqJSON []byte, reqFiles []*os.File) ([]byte, []*os.File, error) {
			// parse json
			resp,respFiles,err := h(ctx, peer, req,reqFiles)
			if err!=nil {
				return nil,nil,err
			}
			// encode json
			return respJSON, respFiles, nil
		},
	}
}

var registry = map[reflect.Type]map[string]struct{}{}

func Register[API,Req,Resp any](method string) Method[API,Req,Resp] {
	t := reflect.TypeFor[API]()
	if _, ok := registry[t]; !ok {
		registry[t] = map[string]struct{}{} 
	}
	if _, ok := registry[t][method]; ok {
		panic(fmt.Errorf("duplicate method %T.%q",utils.Zero[API](),method))
	}
	registry[t][method] = struct{}{} 
	return Method[API,Req,Resp]{method:method}
}

type ServerAddr[API any] struct {
	addr net.UnixAddr
}

func (m Method[API,Req,Resp]) Call(ctx context.Context, addr ServerAddr[API], req Req, reqFiles []*os.File) (Resp, []*os.File, error) {
	var zero Resp
	conn, err := (&net.Dialer{}).DialContext(ctx, addr.addr.Net, addr.addr.String())
	if err!=nil {
		return zero,nil,fmt.Errorf("Dial(%q): %w",addr,err)
	}
	// send
	// recv
	// return
}

type Server[API any] struct {
	l *net.UnixListener
	addr ServerAddr[API] 
}

func (server *Server[API]) Addr() ServerAddr[API] { return server.addr }

func (server *Server[API]) Run(ctx context.Context, handlers ...MethodHandler[API]) error {
	byMethod := map[string]MethodHandler[API]{}
	// collect by method, assert that are methods have handlers.
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			<-ctx.Done()
			server.l.Close()
			return nil
		})
		for ctx.Err()==nil {
			conn,err := server.l.AcceptUnix()
			if err!=nil {
				return fmt.Errorf("AcceptUnix(): %w", err)
			}
			s.Spawn(func() error {
				defer func() { _ = conn.Close() }()
				method := "" //TODO
				h,ok := byMethod[method]
				if !ok {
					return nil
				}
				// recv	
				defer func() { 
					for _,f := range reqFiles {
						_ = f.Close()
					}
				}()
				resp,respFiles,err := h.handler(ctx,req,reqFiles)
				if err!=nil {
					log.Printf("Serve[%q]: %w",err)
					return nil
				}
				defer func() {
					for _,f := range respFiles {
						_ = f.Close()
					}
				}()
				// send
				return nil
			})
		}
		return ctx.Err()
	})
}

// WithChild gives run a listening socket to inherit and starts task immediately.
// When task returns, WithChild cancels run's context and waits for run.
func WithServer[API any](path utils.Option[utils.AbsPath], f func(*Server[API]) error) error {
	addr := net.UnixAddr{Name: "@qwen-box-" + rand.Text(), Net: "unix"}
	if path,ok := path.Get(); ok {
		addr.Name = path.String()
	}
	l, err := net.ListenUnix("unix", &addr)
	if err != nil {
		return fmt.Errorf("ListenUnix(%q): %w", addr, err)
	}
	defer func() { _ = l.Close() }()
	return f(&Server[API]{addr,l})
}
