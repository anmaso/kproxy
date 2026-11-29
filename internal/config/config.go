// Package config lee la configuración de Kproxy desde variables de entorno.
package config

import (
	"os"
	"strconv"
	"strings"
)

// Config es la configuración del control plane.
type Config struct {
	// Listen es la dirección HTTP donde escucha Kproxy (UI, API y proxy a mitmweb).
	Listen string
	// Namespace es el único namespace que Kproxy observa y modifica.
	Namespace string
	// MitmImage es la imagen del agente (mitmproxy + iptables + kproxy-agent).
	MitmImage string
	// ProxyPort, WebPort y ControlPort son los puertos del agente dentro del pod.
	ProxyPort   int32
	WebPort     int32
	ControlPort int32
	// ReversePortBase es el primer puerto de escucha del pod de mitmproxy en modo Service.
	ReversePortBase int32
	// MitmUID es el uid con el que corre mitmproxy (se excluye de la redirección saliente).
	MitmUID int64
	// Password, si no está vacío, protege la UI con autenticación básica.
	Password string
	// DefaultOutboundPorts son los puertos salientes que se capturan por defecto.
	DefaultOutboundPorts []int32
}

// FromEnv construye la configuración a partir del entorno.
func FromEnv() Config {
	return Config{
		Listen:               env("KPROXY_LISTEN", ":8080"),
		Namespace:            namespace(),
		MitmImage:            env("KPROXY_MITM_IMAGE", "ghcr.io/anmaso/kproxy-mitm:latest"),
		ProxyPort:            int32(envInt("KPROXY_AGENT_PROXY_PORT", 15080)),
		WebPort:              int32(envInt("KPROXY_AGENT_WEB_PORT", 15081)),
		ControlPort:          int32(envInt("KPROXY_AGENT_CONTROL_PORT", 15082)),
		ReversePortBase:      int32(envInt("KPROXY_REVERSE_PORT_BASE", 15100)),
		MitmUID:              int64(envInt("KPROXY_MITM_UID", 2307)),
		Password:             os.Getenv("KPROXY_PASSWORD"),
		DefaultOutboundPorts: ParsePorts(env("KPROXY_DEFAULT_OUTBOUND_PORTS", "80")),
	}
}

// ParsePorts convierte "80, 8080" en []int32{80, 8080}, ignorando valores inválidos.
func ParsePorts(s string) []int32 {
	var out []int32
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err == nil && n > 0 && n < 65536 {
			out = append(out, int32(n))
		}
	}
	return out
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

func namespace() string {
	if ns := os.Getenv("KPROXY_NAMESPACE"); ns != "" {
		return ns
	}
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return "default"
}
