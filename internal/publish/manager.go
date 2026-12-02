package publish

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"nori/internal/auth"
	"nori/internal/config"
	"nori/internal/docker"
	"nori/internal/store"
)

const (
	targetCacheTTL  = 5 * time.Second
	shutdownTimeout = 5 * time.Second
)

// PoolAssignment describes one persisted publish port assignment for Settings and MCP.
type PoolAssignment struct {
	ServiceID     int64  `json:"service_id"`
	ServiceName   string `json:"service_name"`
	Port          int    `json:"port"`
	ContainerPort int    `json:"container_port"`
	RequireAuth   bool   `json:"require_auth"`
	Active        bool   `json:"active"`
	Status        string `json:"status"`
}

// PoolSnapshot reports the configured publish pool state and current assignments.
type PoolSnapshot struct {
	Enabled        bool             `json:"enabled"`
	RangeStart     int              `json:"range_start"`
	RangeEnd       int              `json:"range_end"`
	Bind           string           `json:"bind"`
	Scheme         string           `json:"scheme"`
	Network        string           `json:"network"`
	TotalPorts     int              `json:"total_ports"`
	AvailablePorts int              `json:"available_ports"`
	Assignments    []PoolAssignment `json:"assignments"`
}

type routeConfig struct {
	serviceID     int64
	serviceName   string
	containerPort int
	requireAuth   bool
}

type portListener struct {
	port   int
	ln     net.Listener
	server *http.Server
	route  atomic.Pointer[routeConfig]
}

type cachedTarget struct {
	ip      string
	expires time.Time
}

// Manager owns the pool of per-service HTTP reverse-proxy listeners.
type Manager struct {
	cfg           config.PublishConfig
	store         *store.Store
	docker        docker.Client
	auth          *auth.Auth
	selfContainer string

	mu         sync.Mutex
	listeners  map[int]*portListener
	bindErrors map[int]error

	cacheMu     sync.Mutex
	targetCache map[string]cachedTarget
}

func NewManager(cfg config.PublishConfig, st *store.Store, dk docker.Client, a *auth.Auth, selfContainer string) *Manager {
	return &Manager{
		cfg:           cfg,
		store:         st,
		docker:        dk,
		auth:          a,
		selfContainer: selfContainer,
		listeners:     make(map[int]*portListener),
		bindErrors:    make(map[int]error),
		targetCache:   make(map[string]cachedTarget),
	}
}

// Config returns the active publish pool configuration.
func (m *Manager) Config() config.PublishConfig {
	return m.cfg
}

// Bootstrap ensures the shared publish network exists and attempts best-effort
// attachment of Nori's own container when running inside Docker/Podman.
func (m *Manager) Bootstrap(ctx context.Context) error {
	if !m.cfg.Enabled() {
		return nil
	}
	if err := m.docker.EnsurePublishNetwork(ctx, m.cfg.Network); err != nil {
		return err
	}
	if m.selfContainer != "" {
		if err := m.docker.ConnectSelfToNetwork(ctx, m.selfContainer, m.cfg.Network); err != nil {
			log.Printf("publish: %v", err)
		}
	}
	return nil
}

// Reconcile synchronizes active HTTP listeners against persisted service
// publish configurations. Listeners on unchanged ports update their route
// config in place without dropping the socket.
func (m *Manager) Reconcile(ctx context.Context) error {
	services, err := m.store.ListServices(ctx)
	if err != nil {
		return err
	}

	desired := make(map[int]*routeConfig)
	if m.cfg.Enabled() {
		for _, svc := range services {
			if !svc.PublishEnabled || svc.PublishPort == nil {
				continue
			}
			port := *svc.PublishPort
			if !m.cfg.Contains(port) {
				log.Printf("publish: service %q has assigned port %d outside configured pool %d-%d; not binding",
					svc.Name, port, m.cfg.RangeStart, m.cfg.RangeEnd)
				continue
			}
			desired[port] = &routeConfig{
				serviceID:     svc.ID,
				serviceName:   svc.Name,
				containerPort: svc.PublishContainerPort,
				requireAuth:   svc.PublishRequireAuth,
			}
		}
	}

	var toClose []*portListener
	m.mu.Lock()
	for port, pl := range m.listeners {
		if route, ok := desired[port]; ok {
			pl.route.Store(route)
			delete(m.bindErrors, port)
			delete(desired, port)
		} else {
			toClose = append(toClose, pl)
			delete(m.listeners, port)
			delete(m.bindErrors, port)
		}
	}
	for port := range m.bindErrors {
		if _, ok := desired[port]; !ok {
			delete(m.bindErrors, port)
		}
	}
	for port, route := range desired {
		pl, err := m.startListener(port, route)
		if err != nil {
			log.Printf("publish: failed to bind %s:%d for %q: %v", m.cfg.Bind, port, route.serviceName, err)
			m.bindErrors[port] = err
			continue
		}
		m.listeners[port] = pl
		delete(m.bindErrors, port)
	}
	m.mu.Unlock()

	for _, pl := range toClose {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		_ = pl.server.Shutdown(shutCtx)
		cancel()
	}
	return nil
}

func (m *Manager) startListener(port int, route *routeConfig) (*portListener, error) {
	addr := net.JoinHostPort(m.cfg.Bind, fmt.Sprintf("%d", port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	pl := &portListener{port: port, ln: ln}
	pl.route.Store(route)
	pl.server = &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.servePort(pl, w, r) }),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := pl.server.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("publish: listener :%d stopped: %v", port, err)
		}
	}()
	return pl, nil
}

// InvalidateTarget drops any cached container IP for serviceName.
func (m *Manager) InvalidateTarget(serviceName string) {
	m.cacheMu.Lock()
	delete(m.targetCache, serviceName)
	m.cacheMu.Unlock()
}

// Shutdown gracefully stops all active publish listeners.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	active := make([]*portListener, 0, len(m.listeners))
	for port, pl := range m.listeners {
		active = append(active, pl)
		delete(m.listeners, port)
	}
	m.mu.Unlock()

	var firstErr error
	for _, pl := range active {
		if err := pl.server.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ServiceStatus returns one of "disabled", "pool_disabled", "out_of_range",
// "error", or "active".
func (m *Manager) ServiceStatus(svc *store.Service) string {
	if svc == nil || !svc.PublishEnabled || svc.PublishPort == nil {
		return "disabled"
	}
	if !m.cfg.Enabled() {
		return "pool_disabled"
	}
	port := *svc.PublishPort
	if !m.cfg.Contains(port) {
		return "out_of_range"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, hasErr := m.bindErrors[port]; hasErr {
		return "error"
	}
	if _, ok := m.listeners[port]; ok {
		return "active"
	}
	return "error"
}

// PoolSnapshot returns a read-only summary of the port pool and assignments.
func (m *Manager) PoolSnapshot(ctx context.Context) (PoolSnapshot, error) {
	services, err := m.store.ListServices(ctx)
	if err != nil {
		return PoolSnapshot{}, err
	}
	snap := PoolSnapshot{
		Enabled:     m.cfg.Enabled(),
		RangeStart:  m.cfg.RangeStart,
		RangeEnd:    m.cfg.RangeEnd,
		Bind:        m.cfg.Bind,
		Scheme:      m.cfg.Scheme,
		Network:     m.cfg.Network,
		TotalPorts:  m.cfg.Size(),
		Assignments: []PoolAssignment{},
	}
	inPoolUsed := 0
	for _, svc := range services {
		if !svc.PublishEnabled || svc.PublishPort == nil {
			continue
		}
		port := *svc.PublishPort
		status := m.ServiceStatus(svc)
		if m.cfg.Contains(port) {
			inPoolUsed++
		}
		snap.Assignments = append(snap.Assignments, PoolAssignment{
			ServiceID:     svc.ID,
			ServiceName:   svc.Name,
			Port:          port,
			ContainerPort: svc.PublishContainerPort,
			RequireAuth:   svc.PublishRequireAuth,
			Active:        status == "active",
			Status:        status,
		})
	}
	sort.Slice(snap.Assignments, func(i, j int) bool {
		return snap.Assignments[i].Port < snap.Assignments[j].Port
	})
	if snap.TotalPorts >= inPoolUsed {
		snap.AvailablePorts = snap.TotalPorts - inPoolUsed
	}
	return snap, nil
}
