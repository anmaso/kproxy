// Package config reads Kproxy's configuration from environment variables.
package config

import (
	"os"
	"strconv"
	"strings"
)

// Config is the control plane configuration.
type Config struct {
	// Listen is the HTTP address Kproxy listens on (UI, API and proxy to mitmweb).
	Listen string
	// Namespace is the only namespace Kproxy watches and modifies.
	Namespace string
	// MitmImage is the agent image (mitmproxy + iptables + kproxy-agent).
	MitmImage string
	// ProxyPort, WebPort and ControlPort are the agent ports inside the pod.
	ProxyPort   int32
	WebPort     int32
	ControlPort int32
	// ReversePortBase is the first listen port of the mitmproxy pod in Service mode.
	ReversePortBase int32
	// MitmUID is the uid mitmproxy runs as (excluded from outbound redirection).
	MitmUID int64
	// Password, if not empty, protects the UI with basic authentication.
	Password string
	// DefaultOutboundPorts are the outbound ports captured by default.
	DefaultOutboundPorts []int32
}

// FromEnv builds the configuration from the environment.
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

// ParsePorts turns "80, 8080" into []int32{80, 8080}, ignoring invalid values.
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
