// Package capture manages the lifecycle of traffic captures.
package capture

import "time"

// Mode is how traffic is intercepted.
type Mode string

const (
	// ModeAuto tries the ephemeral container and falls back to Service mode if it fails.
	ModeAuto Mode = "auto"
	// ModeEphemeral injects an ephemeral container with mitmproxy and iptables into the pod.
	ModeEphemeral Mode = "ephemeral"
	// ModeService points a Service at a mitmproxy pod running as a reverse proxy.
	ModeService Mode = "service"
)

// Status is the state of a capture.
type Status string

const (
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	StatusStopping Status = "stopping"
	StatusFailed   Status = "failed"
	StatusStopped  Status = "stopped"
)

// Active reports whether the capture still holds its target.
func (s Status) Active() bool {
	return s == StatusStarting || s == StatusRunning || s == StatusStopping
}

// Kind is the type of target chosen by the user.
type Kind string

const (
	KindPod        Kind = "pod"
	KindDeployment Kind = "deployment"
	KindService    Kind = "service"
)

// CreateRequest is what the UI sends to create a capture.
type CreateRequest struct {
	Kind          Kind    `json:"kind"`
	Name          string  `json:"name"`
	Pod           string  `json:"pod,omitempty"`
	Port          int32   `json:"port"`
	Mode          Mode    `json:"mode,omitempty"`
	OutboundPorts []int32 `json:"outboundPorts,omitempty"`
}

// Capture is a capture plus everything needed to stop it, even after Kproxy restarts.
type Capture struct {
	ID            string `json:"id"`
	RequestedMode Mode   `json:"requestedMode"`
	Mode          Mode   `json:"mode"`
	Kind          Kind   `json:"kind"`
	Name          string `json:"name"`

	// Watched pod and container port (ephemeral mode).
	Pod     string `json:"pod,omitempty"`
	PodPort int32  `json:"podPort,omitempty"`
	// Service and Service port (Service mode, and the fallback in auto mode).
	Service     string `json:"service,omitempty"`
	ServicePort int32  `json:"servicePort,omitempty"`

	OutboundPorts []int32 `json:"outboundPorts,omitempty"`

	// Resources created.
	Container     string `json:"container,omitempty"`
	MitmPod       string `json:"mitmPod,omitempty"`
	ShadowService string `json:"shadowService,omitempty"`

	// WebAddr is mitmweb's host:port while the capture is running.
	WebAddr string `json:"webAddr,omitempty"`
	// ControlAddr is the host:port of the agent's control port.
	ControlAddr string `json:"controlAddr,omitempty"`
	Token       string `json:"token"`

	Status    Status    `json:"status"`
	Message   string    `json:"message,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// View is the public form of a capture (no secrets) returned by the API.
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

// View returns the public view of the capture.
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

// Labels and annotations Kproxy sets on the resources it manages.
const (
	LabelManagedBy     = "app.kubernetes.io/managed-by"
	ManagedByValue     = "kproxy"
	LabelCapture       = "kproxy.io/capture"
	AnnotationOriginal = "kproxy.io/original-service"
	AnnotationCapture  = "kproxy.io/capture"
)
