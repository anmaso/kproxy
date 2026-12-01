package capture

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func joinPorts(ps []int32) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = strconv.Itoa(int(p))
	}
	return strings.Join(s, ",")
}

// agentEnv returns the agent's common environment variables.
func (m *Manager) agentEnv(c *Capture, mode string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "KPROXY_MODE", Value: mode},
		{Name: "KPROXY_TOKEN", Value: c.Token},
		{Name: "KPROXY_PROXY_PORT", Value: strconv.Itoa(int(m.cfg.ProxyPort))},
		{Name: "KPROXY_WEB_PORT", Value: strconv.Itoa(int(m.cfg.WebPort))},
		{Name: "KPROXY_CONTROL_PORT", Value: strconv.Itoa(int(m.cfg.ControlPort))},
		{Name: "KPROXY_MITM_UID", Value: strconv.Itoa(int(m.cfg.MitmUID))},
	}
}

// ephemeralContainer builds the ephemeral container injected into the pod.
func (m *Manager) ephemeralContainer(c *Capture) corev1.EphemeralContainer {
	env := append(m.agentEnv(c, "transparent"),
		corev1.EnvVar{Name: "KPROXY_INBOUND_PORTS", Value: strconv.Itoa(int(c.PodPort))},
		corev1.EnvVar{Name: "KPROXY_OUTBOUND_PORTS", Value: joinPorts(c.OutboundPorts)},
	)
	return corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name:                     c.Container,
		Image:                    m.cfg.MitmImage,
		ImagePullPolicy:          corev1.PullIfNotPresent,
		Env:                      env,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:    ptr.To[int64](0),
			RunAsNonRoot: ptr.To(false),
			Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN", "NET_RAW"}},
		},
	}}
}

// startEphemeral injects the agent into the pod and waits for mitmweb to respond.
func (m *Manager) startEphemeral(ctx context.Context, id string) error {
	c, _ := m.Get(id)
	pods := m.cs.CoreV1().Pods(m.ns)
	pod, err := pods.Get(ctx, c.Pod, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading pod: %w", err)
	}
	if pod.Status.PodIP == "" {
		return fmt.Errorf("pod %s has no IP yet", pod.Name)
	}
	c.Container = "kproxy-" + c.ID
	m.update(id, func(x *Capture) { x.Container = c.Container })

	pod.Spec.EphemeralContainers = append(pod.Spec.EphemeralContainers, m.ephemeralContainer(&c))
	if _, err := pods.UpdateEphemeralContainers(ctx, pod.Name, pod, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("could not add the ephemeral container: %w", err)
	}

	podIP := pod.Status.PodIP
	control := net.JoinHostPort(podIP, strconv.Itoa(int(m.cfg.ControlPort)))
	m.update(id, func(x *Capture) { x.ControlAddr = control })

	agentRunning := false
	err = m.waitFor(ctx, func() (bool, error) {
		p, err := pods.Get(ctx, c.Pod, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		st := ephemeralStatus(p, c.Container)
		if st == nil {
			return false, nil
		}
		if t := st.State.Terminated; t != nil {
			agentRunning = false
			msg := strings.TrimSpace(t.Message)
			if msg == "" {
				msg = t.Reason
			}
			return false, fmt.Errorf("the agent exited (code %d): %s", t.ExitCode, msg)
		}
		if w := st.State.Waiting; w != nil && (strings.Contains(w.Reason, "ImagePull") || w.Reason == "ErrImageNeverPull" || w.Reason == "InvalidImageName") {
			return false, fmt.Errorf("could not pull image %s: %s %s", m.cfg.MitmImage, w.Reason, w.Message)
		}
		agentRunning = st.State.Running != nil
		if !agentRunning {
			return false, nil
		}
		return m.agentHealthy(ctx, control), nil
	})
	if err != nil {
		// If the agent is alive but not responding, try to stop it so it removes its rules.
		// If it already exited there is nothing to stop (and the IP might not answer, delaying the fallback).
		if agentRunning {
			_ = m.stopAgent(context.Background(), control, c.Token)
		}
		return err
	}
	m.update(id, func(x *Capture) {
		x.WebAddr = net.JoinHostPort(podIP, strconv.Itoa(int(m.cfg.WebPort)))
	})
	return nil
}

// stopEphemeral asks the agent to remove its iptables rules and exit.
//
// Ephemeral containers cannot be removed: it stays terminated in the pod until the pod is recreated.
func (m *Manager) stopEphemeral(ctx context.Context, c *Capture) error {
	if c.ControlAddr == "" || c.Container == "" {
		return nil
	}
	p, err := m.cs.CoreV1().Pods(m.ns).Get(ctx, c.Pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	st := ephemeralStatus(p, c.Container)
	if st != nil && st.State.Terminated != nil {
		return nil
	}
	if st == nil || st.State.Running == nil || !m.agentHealthy(ctx, c.ControlAddr) {
		// The container may still be starting: wait until it responds so we can stop it,
		// otherwise it would install its rules with nobody left to remove them.
		wctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		gone := false
		err := m.waitFor(wctx, func() (bool, error) {
			p, err := m.cs.CoreV1().Pods(m.ns).Get(wctx, c.Pod, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				gone = true
				return true, nil
			}
			if err != nil {
				return false, nil
			}
			st := ephemeralStatus(p, c.Container)
			if st == nil {
				return false, nil
			}
			if st.State.Terminated != nil {
				gone = true
				return true, nil
			}
			return st.State.Running != nil && m.agentHealthy(wctx, c.ControlAddr), nil
		})
		if err != nil {
			return fmt.Errorf("the agent never started, so it could not be stopped: %w", err)
		}
		if gone {
			return nil
		}
	}
	if err := m.stopAgent(ctx, c.ControlAddr, c.Token); err != nil {
		return fmt.Errorf("the agent did not respond to the stop request: %w", err)
	}
	return nil
}

// checkEphemeral returns a reason if the capture no longer works.
func (m *Manager) checkEphemeral(ctx context.Context, c *Capture) string {
	p, err := m.cs.CoreV1().Pods(m.ns).Get(ctx, c.Pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "Pod " + c.Pod + " no longer exists."
	}
	if err != nil {
		return ""
	}
	st := ephemeralStatus(p, c.Container)
	if st == nil || st.State.Terminated != nil {
		msg := "The capture agent exited."
		if st != nil && st.State.Terminated.Message != "" {
			msg += " " + strings.TrimSpace(st.State.Terminated.Message)
		}
		return msg
	}
	return ""
}

func ephemeralStatus(p *corev1.Pod, name string) *corev1.ContainerStatus {
	for i := range p.Status.EphemeralContainerStatuses {
		if p.Status.EphemeralContainerStatuses[i].Name == name {
			return &p.Status.EphemeralContainerStatuses[i]
		}
	}
	return nil
}

func (m *Manager) agentHealthy(ctx context.Context, control string) bool {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+control+"/healthz", nil)
	resp, err := m.http.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (m *Manager) stopAgent(ctx context.Context, control, token string) error {
	if control == "" {
		return nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+control+"/stop", nil)
	req.Header.Set("X-Kproxy-Token", token)
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("response %d", resp.StatusCode)
	}
	return nil
}

// waitFor calls cond until it returns true, an error, or time runs out.
func (m *Manager) waitFor(ctx context.Context, cond func() (bool, error)) error {
	for {
		ok, err := cond()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("timed out")
			}
			return fmt.Errorf("cancelled")
		case <-time.After(m.pollInterval):
		}
	}
}
