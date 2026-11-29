// Package capture gestiona el ciclo de vida de las capturas de tráfico.
package capture

import "time"

// Mode es la forma en que se intercepta el tráfico.
type Mode string

const (
	// ModeAuto intenta el contenedor efímero y, si falla, usa el modo Service.
	ModeAuto Mode = "auto"
	// ModeEphemeral inyecta un contenedor efímero con mitmproxy e iptables en el pod.
	ModeEphemeral Mode = "ephemeral"
	// ModeService redirige un Service a un pod de mitmproxy en modo reverse proxy.
	ModeService Mode = "service"
)

// Status es el estado de una captura.
type Status string

const (
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	StatusStopping Status = "stopping"
	StatusFailed   Status = "failed"
	StatusStopped  Status = "stopped"
)

// Active indica si la captura ocupa todavía su objetivo.
func (s Status) Active() bool {
	return s == StatusStarting || s == StatusRunning || s == StatusStopping
}

// Kind es el tipo de objetivo elegido por el usuario.
type Kind string

const (
	KindPod        Kind = "pod"
	KindDeployment Kind = "deployment"
	KindService    Kind = "service"
)

// CreateRequest es lo que pide la UI al crear una captura.
type CreateRequest struct {
	Kind          Kind    `json:"kind"`
	Name          string  `json:"name"`
	Pod           string  `json:"pod,omitempty"`
	Port          int32   `json:"port"`
	Mode          Mode    `json:"mode,omitempty"`
	OutboundPorts []int32 `json:"outboundPorts,omitempty"`
}

// Capture es una captura y todo lo necesario para pararla, también tras reiniciar Kproxy.
type Capture struct {
	ID            string `json:"id"`
	RequestedMode Mode   `json:"requestedMode"`
	Mode          Mode   `json:"mode"`
	Kind          Kind   `json:"kind"`
	Name          string `json:"name"`

	// Pod observado y puerto del contenedor (modo efímero).
	Pod     string `json:"pod,omitempty"`
	PodPort int32  `json:"podPort,omitempty"`
	// Service y puerto del Service (modo Service, y alternativa en modo auto).
	Service     string `json:"service,omitempty"`
	ServicePort int32  `json:"servicePort,omitempty"`

	OutboundPorts []int32 `json:"outboundPorts,omitempty"`

	// Recursos creados.
	Container     string `json:"container,omitempty"`
	MitmPod       string `json:"mitmPod,omitempty"`
	ShadowService string `json:"shadowService,omitempty"`

	// WebAddr es host:puerto de mitmweb cuando la captura está en marcha.
	WebAddr string `json:"webAddr,omitempty"`
	// ControlAddr es host:puerto del puerto de control del agente.
	ControlAddr string `json:"controlAddr,omitempty"`
	Token       string `json:"token"`

	Status    Status    `json:"status"`
	Message   string    `json:"message,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// View es la versión pública de una captura (sin secretos) que devuelve la API.
type View struct {
	ID            string    `json:"id"`
	RequestedMode Mode      `json:"requestedMode"`
	Mode          Mode      `json:"mode"`
	Kind          Kind      `json:"kind"`
	Name          string    `json:"name"`
	Pod           string    `json:"pod,omitempty"`
	PodPort       int32     `json:"podPort,omitempty"`
	Service       string    `json:"service,omitempty"`
	ServicePort   int32     `json:"servicePort,omitempty"`
	OutboundPorts []int32   `json:"outboundPorts,omitempty"`
	Status        Status    `json:"status"`
	Message       string    `json:"message,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	WebURL        string    `json:"webUrl,omitempty"`
}

// View devuelve la vista pública de la captura.
func (c *Capture) View() View {
	v := View{
		ID: c.ID, RequestedMode: c.RequestedMode, Mode: c.Mode, Kind: c.Kind, Name: c.Name,
		Pod: c.Pod, PodPort: c.PodPort, Service: c.Service, ServicePort: c.ServicePort,
		OutboundPorts: c.OutboundPorts, Status: c.Status, Message: c.Message, CreatedAt: c.CreatedAt,
	}
	if c.Status == StatusRunning {
		v.WebURL = "/_kproxy/open/" + c.ID
	}
	return v
}

// Label y anotaciones que Kproxy pone en los recursos que gestiona.
const (
	LabelManagedBy     = "app.kubernetes.io/managed-by"
	ManagedByValue     = "kproxy"
	LabelCapture       = "kproxy.io/capture"
	AnnotationOriginal = "kproxy.io/original-service"
	AnnotationCapture  = "kproxy.io/capture"
)
