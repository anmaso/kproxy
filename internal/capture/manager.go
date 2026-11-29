package capture

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/anmaso/kproxy/internal/config"
)

// ErrNotFound se devuelve cuando la captura no existe.
var ErrNotFound = errors.New("captura no encontrada")

// Manager crea, vigila y para capturas.
type Manager struct {
	cs    kubernetes.Interface
	ns    string
	cfg   config.Config
	store Store
	http  *http.Client
	log   *slog.Logger

	// Tiempos de espera; variables para poder acortarlos en las pruebas.
	startTimeout time.Duration
	pollInterval time.Duration

	mu       sync.Mutex
	captures map[string]*Capture
	running  map[string]*run
}

type run struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewManager crea un Manager.
func NewManager(cs kubernetes.Interface, cfg config.Config, store Store) *Manager {
	return &Manager{
		cs: cs, ns: cfg.Namespace, cfg: cfg, store: store,
		http:         &http.Client{Timeout: 5 * time.Second},
		log:          slog.Default(),
		startTimeout: 3 * time.Minute,
		pollInterval: 2 * time.Second,
		captures:     map[string]*Capture{},
		running:      map[string]*run{},
	}
}

// Load recupera las capturas guardadas y arregla lo que quedó a medias si Kproxy se reinició.
func (m *Manager) Load(ctx context.Context) error {
	list, err := m.store.Load(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	for _, c := range list {
		m.captures[c.ID] = c
	}
	m.mu.Unlock()
	for _, c := range list {
		switch c.Status {
		case StatusStarting, StatusStopping:
			// El arranque o la parada se interrumpió: deshacer todo para no dejar el Service cambiado.
			m.log.Warn("captura interrumpida por un reinicio, limpiando", "id", c.ID)
			cp := *c
			if err := m.teardown(ctx, &cp); err != nil {
				m.update(c.ID, func(c *Capture) { c.Status, c.Message = StatusFailed, "limpieza pendiente: "+err.Error() })
			} else {
				m.update(c.ID, func(c *Capture) {
					c.Status, c.Message = StatusFailed, "Kproxy se reinició mientras la captura arrancaba o paraba; se deshizo"
				})
			}
		}
	}
	m.restoreOrphanServices(ctx)
	return m.persist(ctx)
}

// Run vigila periódicamente las capturas en marcha hasta que se cancela ctx.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.reconcile(ctx)
		}
	}
}

// List devuelve todas las capturas, la más reciente primero.
func (m *Manager) List() []View {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]View, 0, len(m.captures))
	for _, c := range m.captures {
		out = append(out, c.View())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Get devuelve una copia de la captura.
func (m *Manager) Get(id string) (Capture, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.captures[id]
	if !ok {
		return Capture{}, false
	}
	return *c, true
}

// WebAddr devuelve host:puerto de mitmweb si la captura está en marcha.
func (m *Manager) WebAddr(id string) (string, bool) {
	c, ok := m.Get(id)
	if !ok || c.Status != StatusRunning || c.WebAddr == "" {
		return "", false
	}
	return c.WebAddr, true
}

// Create valida la petición, registra la captura y la arranca en segundo plano.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (View, error) {
	if req.Mode == "" {
		req.Mode = ModeAuto
	}
	switch req.Mode {
	case ModeAuto, ModeEphemeral, ModeService:
	default:
		return View{}, fmt.Errorf("modo desconocido: %q", req.Mode)
	}
	r, err := resolve(ctx, m.cs, m.ns, req)
	if err != nil {
		return View{}, err
	}
	canEphemeral := r.pod != nil && r.podPort > 0
	canService := r.service != nil && r.servicePort > 0
	switch {
	case req.Mode == ModeEphemeral && !canEphemeral:
		return View{}, fmt.Errorf("no hay ningún pod en marcha para %s/%s", req.Kind, req.Name)
	case req.Mode == ModeService && !canService:
		return View{}, fmt.Errorf("el modo Service necesita un Service que exponga el puerto %d", req.Port)
	case req.Mode == ModeAuto && !canEphemeral && !canService:
		return View{}, fmt.Errorf("no hay ningún pod en marcha ni Service para %s/%s", req.Kind, req.Name)
	}

	outbound := req.OutboundPorts
	if outbound == nil {
		outbound = m.cfg.DefaultOutboundPorts
	}
	c := &Capture{
		ID:            newID(),
		RequestedMode: req.Mode,
		Kind:          req.Kind,
		Name:          req.Name,
		OutboundPorts: outbound,
		Token:         newToken(),
		Status:        StatusStarting,
		CreatedAt:     time.Now().UTC(),
	}
	if canEphemeral {
		c.Pod, c.PodPort = r.pod.Name, r.podPort
	}
	if canService {
		c.Service, c.ServicePort = r.service.Name, r.servicePort
	}
	c.Mode = req.Mode
	if req.Mode == ModeAuto {
		c.Mode = ModeEphemeral
		if !canEphemeral {
			c.Mode = ModeService
		}
	}

	m.mu.Lock()
	for _, o := range m.captures {
		if !o.Status.Active() {
			continue
		}
		if c.Mode == ModeEphemeral && o.Mode == ModeEphemeral && o.Pod == c.Pod {
			m.mu.Unlock()
			return View{}, fmt.Errorf("el pod %s ya se está capturando", c.Pod)
		}
		if c.Service != "" && o.Mode == ModeService && o.Service == c.Service {
			m.mu.Unlock()
			return View{}, fmt.Errorf("el service %s ya se está capturando", c.Service)
		}
	}
	m.captures[c.ID] = c
	runCtx, cancel := context.WithTimeout(context.Background(), m.startTimeout)
	rn := &run{cancel: cancel, done: make(chan struct{})}
	m.running[c.ID] = rn
	view := c.View()
	m.mu.Unlock()

	if err := m.persist(ctx); err != nil {
		m.log.Error("guardando estado", "err", err)
	}
	go func() {
		defer close(rn.done)
		defer cancel()
		m.start(runCtx, c.ID)
	}()
	return view, nil
}

// start arranca la captura según su modo, con la alternativa del modo auto.
func (m *Manager) start(ctx context.Context, id string) {
	c, _ := m.Get(id)
	var err error
	if c.Mode == ModeEphemeral {
		err = m.startEphemeral(ctx, id)
		if err != nil && c.RequestedMode == ModeAuto && c.Service != "" && ctx.Err() == nil {
			m.log.Warn("contenedor efímero falló, usando modo Service", "id", id, "err", err)
			first := err
			m.update(id, func(c *Capture) {
				c.Mode = ModeService
				c.Message = "El contenedor efímero falló (" + first.Error() + "). Se usa el modo Service: solo se ve el tráfico entrante por el Service."
			})
			err = m.startService(ctx, id)
		}
	} else {
		err = m.startService(ctx, id)
	}
	if err != nil {
		m.log.Error("la captura no arrancó", "id", id, "err", err)
		cur, _ := m.Get(id)
		if cur.Mode == ModeService {
			if terr := m.teardownService(context.Background(), &cur); terr != nil {
				err = fmt.Errorf("%v; además falló la limpieza: %v", err, terr)
			}
		}
		m.update(id, func(c *Capture) {
			c.Status = StatusFailed
			c.WebAddr = ""
			if c.Message != "" {
				c.Message += " "
			}
			c.Message += "Error: " + err.Error()
		})
	} else {
		m.update(id, func(c *Capture) { c.Status = StatusRunning })
		m.log.Info("captura en marcha", "id", id)
	}
	_ = m.persist(context.Background())
}

// Delete para la captura (si sigue activa) y la borra de la lista.
func (m *Manager) Delete(ctx context.Context, id string) error {
	m.mu.Lock()
	c, ok := m.captures[id]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	rn := m.running[id]
	c.Status = StatusStopping
	m.mu.Unlock()

	if rn != nil {
		rn.cancel()
		<-rn.done
	}
	cur, _ := m.Get(id)
	if err := m.teardown(ctx, &cur); err != nil {
		m.update(id, func(c *Capture) { c.Status, c.Message = StatusFailed, "No se pudo parar: "+err.Error() })
		_ = m.persist(ctx)
		return err
	}
	m.mu.Lock()
	delete(m.captures, id)
	delete(m.running, id)
	m.mu.Unlock()
	return m.persist(ctx)
}

// teardown deshace todo lo que haya creado la captura. Es idempotente.
func (m *Manager) teardown(ctx context.Context, c *Capture) error {
	if c.Mode == ModeService {
		return m.teardownService(ctx, c)
	}
	return m.stopEphemeral(ctx, c)
}

// reconcile detecta capturas cuyo pod desapareció o cuyo agente murió.
func (m *Manager) reconcile(ctx context.Context) {
	m.mu.Lock()
	var list []Capture
	for _, c := range m.captures {
		if c.Status == StatusRunning {
			list = append(list, *c)
		}
	}
	m.mu.Unlock()
	changed := false
	for _, c := range list {
		var problem string
		if c.Mode == ModeEphemeral {
			problem = m.checkEphemeral(ctx, &c)
		} else {
			problem = m.checkService(ctx, &c)
		}
		if problem != "" {
			changed = true
			m.log.Warn("captura caída", "id", c.ID, "motivo", problem)
			m.update(c.ID, func(x *Capture) { x.Status, x.Message, x.WebAddr = StatusStopped, problem, "" })
		}
	}
	if changed {
		_ = m.persist(ctx)
	}
}

func (m *Manager) update(id string, f func(*Capture)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.captures[id]; ok {
		f(c)
	}
}

func (m *Manager) persist(ctx context.Context) error {
	m.mu.Lock()
	list := make([]*Capture, 0, len(m.captures))
	for _, c := range m.captures {
		cp := *c
		list = append(list, &cp)
	}
	m.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	return m.store.Save(ctx, list)
}

func newID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
