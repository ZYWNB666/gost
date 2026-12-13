// Package handler registers image-cache variants of the existing GOST proxy
// handlers. Authentication, bypass rules and proxy chains remain in GOST.
package handler

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-gost/core/chain"
	"github.com/go-gost/core/handler"
	"github.com/go-gost/core/metadata"
	"github.com/go-gost/gost/internal/imagecache"
	httpHandler "github.com/go-gost/x/handler/http"
	socksHandler "github.com/go-gost/x/handler/socks/v5"
	"github.com/go-gost/x/registry"
)

func init() {
	registry.HandlerRegistry().Register("http-image-cache", NewHTTP)
	registry.HandlerRegistry().Register("socks5-image-cache", NewSOCKS5)
}

func NewHTTP(opts ...handler.Option) handler.Handler {
	return &wrapped{factory: httpHandler.NewHandler, opts: opts}
}
func NewSOCKS5(opts ...handler.Option) handler.Handler {
	return &wrapped{factory: socksHandler.NewHandler, opts: opts}
}

type wrapped struct {
	factory func(...handler.Option) handler.Handler
	opts    []handler.Option
	base    handler.Handler
	direct  *imagecache.Dialer
	release func()
	once    sync.Once
}

func (h *wrapped) Init(md metadata.Metadata) error {
	var options handler.Options
	for _, opt := range h.opts {
		opt(&options)
	}
	if options.Router == nil {
		return fmt.Errorf("image cache handler requires a GOST router")
	}
	path := "/etc/gost/image-cache.yaml"
	if md != nil {
		if p, ok := md.Get("imageCache.config").(string); ok && p != "" {
			path = p
		}
	}
	var infof, warnf func(string, ...any)
	if options.Logger != nil {
		infof, warnf = options.Logger.Infof, options.Logger.Warnf
	}
	m, release, err := acquire(path, infof, warnf)
	if err != nil {
		return err
	}
	h.release = release
	router := &cacheRouter{Router: options.Router, manager: m}
	if canShareConnections(options) {
		h.direct = m.NewDirectDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
			return options.Router.Dial(ctx, network, address)
		})
		router.direct = h.direct
	}
	opts := append(append([]handler.Option(nil), h.opts...), handler.RouterOption(router))
	h.base = h.factory(opts...)
	if err := h.base.Init(tunnelMetadata{md}); err != nil {
		h.Close()
		return err
	}
	return nil
}

func (h *wrapped) Handle(ctx context.Context, conn net.Conn, opts ...handler.HandleOption) error {
	return h.base.Handle(ctx, conn, opts...)
}

func (h *wrapped) Close() error {
	var err error
	h.once.Do(func() {
		if c, ok := h.base.(io.Closer); ok {
			err = c.Close()
		}
		if h.direct != nil {
			h.direct.CloseIdleConnections()
		}
		if h.release != nil {
			h.release()
		}
	})
	return err
}

type cacheRouter struct {
	chain.Router
	manager *imagecache.Manager
	direct  *imagecache.Dialer
}

// The route of a chained, client-bound or dynamically resolved connection
// may depend on the particular caller. Keep those transports tunnel-local.
func canShareConnections(options handler.Options) bool {
	r := options.Router.Options()
	return r != nil && options.Auther == nil && options.Auth == nil &&
		r.Chain == nil && r.Resolver == nil && r.HostMapper == nil && !strings.Contains(r.IfceName, "auto")
}

func (r *cacheRouter) Dial(ctx context.Context, network, address string, opts ...chain.DialOption) (net.Conn, error) {
	if r.direct != nil && len(opts) == 0 {
		return r.direct.Dial(ctx, network, address)
	}
	return r.manager.Dial(ctx, network, address, func(ctx context.Context, network, address string) (net.Conn, error) {
		return r.Router.Dial(ctx, network, address, opts...)
	})
}

// The cache owns TLS termination. Outer sniffing/MITM would terminate the same
// connection twice and would turn CA file errors into service startup errors.
type tunnelMetadata struct{ metadata.Metadata }

func (m tunnelMetadata) Get(k string) any {
	switch k {
	case "sniffing":
		return false
	case "mitm.certFile", "mitm.caCertFile", "mitm.keyFile", "mitm.caKeyFile":
		return ""
	}
	if m.Metadata == nil {
		return nil
	}
	return m.Metadata.Get(k)
}
func (m tunnelMetadata) IsExists(k string) bool { return m.Get(k) != nil }
func (m tunnelMetadata) Set(k string, v any) {
	if m.Metadata != nil {
		m.Metadata.Set(k, v)
	}
}

var pool = struct {
	sync.Mutex
	entries map[string]*sharedManager
}{entries: make(map[string]*sharedManager)}

type sharedManager struct {
	manager    *imagecache.Manager
	references int
}

func acquire(path string, infof, warnf func(string, ...any)) (*imagecache.Manager, func(), error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	pool.Lock()
	defer pool.Unlock()
	s := pool.entries[path]
	if s == nil {
		s = &sharedManager{manager: imagecache.New(path, infof, warnf)}
		pool.entries[path] = s
	}
	s.references++
	return s.manager, func() {
		pool.Lock()
		defer pool.Unlock()
		s.references--
		if s.references == 0 {
			delete(pool.entries, path)
			s.manager.Close()
		}
	}, nil
}
