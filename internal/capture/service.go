package capture

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
)

// originalService is what Kproxy changes in the Service, saved in an annotation to restore it.
type originalService struct {
	Capture  string               `json:"capture"`
	Selector map[string]string    `json:"selector"`
	Ports    []corev1.ServicePort `json:"ports"`
}

func decodeOriginal(raw string) (*originalService, error) {
	if raw == "" {
		return nil, nil
	}
	var o originalService
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return nil, err
	}
	return &o, nil
}

func shadowName(id string) string  { return "kproxy-" + id + "-orig" }
func mitmPodName(id string) string { return "kproxy-" + id + "-mitm" }

// reverseModes returns one mitmproxy mode per Service port.
//
// The chosen port is captured as HTTP; the rest are forwarded as raw TCP,
// so the whole Service keeps working while it points at mitmproxy.
func (m *Manager) reverseModes(ns, shadow string, ports []corev1.ServicePort, captured int32) []string {
	var modes []string
	for i, p := range ports {
		scheme := "tcp"
		if p.Port == captured {
			scheme = "http"
		}
		modes = append(modes, fmt.Sprintf("reverse:%s://%s.%s.svc:%d@%d", scheme, shadow, ns, p.Port, m.cfg.ReversePortBase+int32(i)))
	}
	return modes
}

func joinModes(modes []string) string {
	out := ""
	for i, s := range modes {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

// mitmPod builds the mitmproxy pod in reverse proxy mode. It complies with Pod Security "restricted".
func (m *Manager) mitmPod(c *Capture, modes []string, ports []corev1.ServicePort) *corev1.Pod {
	var cports []corev1.ContainerPort
	for i, p := range ports {
		cports = append(cports, corev1.ContainerPort{Name: fmt.Sprintf("p%d", i), ContainerPort: m.cfg.ReversePortBase + int32(i), Protocol: p.Protocol})
	}
	cports = append(cports,
		corev1.ContainerPort{Name: "web", ContainerPort: m.cfg.WebPort},
		corev1.ContainerPort{Name: "control", ContainerPort: m.cfg.ControlPort},
	)
	env := append(m.agentEnv(c, "reverse"), corev1.EnvVar{Name: "KPROXY_REVERSE_MODES", Value: joinModes(modes)})
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   c.MitmPod,
			Labels: map[string]string{LabelManagedBy: ManagedByValue, LabelCapture: c.ID},
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				RunAsUser:      ptr.To(m.cfg.MitmUID),
				RunAsGroup:     ptr.To(m.cfg.MitmUID),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:            "mitmproxy",
				Image:           m.cfg.MitmImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env:             env,
				Ports:           cports,
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(m.cfg.ControlPort)}},
					PeriodSeconds: 2,
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
}

// startService creates the shadow Service and the mitmproxy pod, then redirects the Service.
func (m *Manager) startService(ctx context.Context, id string) error {
	c, _ := m.Get(id)
	svcs := m.cs.CoreV1().Services(m.ns)
	svc, err := svcs.Get(ctx, c.Service, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading service: %w", err)
	}
	if svc.Annotations[AnnotationOriginal] != "" {
		return fmt.Errorf("service %s is already redirected by Kproxy", svc.Name)
	}
	if len(svc.Spec.Selector) == 0 {
		return fmt.Errorf("service %s has no selector", svc.Name)
	}
	if svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("service %s is headless; Service mode does not support it", svc.Name)
	}
	for _, p := range svc.Spec.Ports {
		if p.Protocol != "" && p.Protocol != corev1.ProtocolTCP {
			return fmt.Errorf("service %s has %s ports; Service mode only supports TCP", svc.Name, p.Protocol)
		}
	}

	c.ShadowService, c.MitmPod = shadowName(id), mitmPodName(id)
	m.update(id, func(x *Capture) { x.ShadowService, x.MitmPod = c.ShadowService, c.MitmPod })

	// 1. Shadow Service with the original selector, so mitmproxy can reach the real pods.
	shadow := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   c.ShadowService,
			Labels: map[string]string{LabelManagedBy: ManagedByValue, LabelCapture: id},
		},
		Spec: corev1.ServiceSpec{Selector: svc.Spec.Selector},
	}
	for _, p := range svc.Spec.Ports {
		shadow.Spec.Ports = append(shadow.Spec.Ports, corev1.ServicePort{Name: p.Name, Port: p.Port, TargetPort: p.TargetPort, Protocol: p.Protocol})
	}
	if _, err := svcs.Create(ctx, shadow, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating shadow service: %w", err)
	}

	// 2. mitmproxy pod.
	modes := m.reverseModes(m.ns, c.ShadowService, svc.Spec.Ports, c.ServicePort)
	pods := m.cs.CoreV1().Pods(m.ns)
	if _, err := pods.Create(ctx, m.mitmPod(&c, modes, svc.Spec.Ports), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating mitmproxy pod: %w", err)
	}
	var podIP string
	err = m.waitFor(ctx, func() (bool, error) {
		p, err := pods.Get(ctx, c.MitmPod, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		for _, cs := range p.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName") {
				return false, fmt.Errorf("could not pull image %s: %s", m.cfg.MitmImage, w.Reason)
			}
			if cs.LastTerminationState.Terminated != nil || cs.State.Terminated != nil {
				return false, fmt.Errorf("the mitmproxy pod exited with an error")
			}
		}
		if p.Status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("the mitmproxy pod failed")
		}
		podIP = p.Status.PodIP
		return podReady(p) && podIP != "", nil
	})
	if err != nil {
		return err
	}

	// 3. Point the Service at the mitmproxy pod, saving its original state.
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		s, err := svcs.Get(ctx, c.Service, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if s.Annotations[AnnotationOriginal] != "" {
			return fmt.Errorf("service %s is already redirected by Kproxy", s.Name)
		}
		orig, _ := json.Marshal(originalService{Capture: id, Selector: s.Spec.Selector, Ports: s.Spec.Ports})
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[AnnotationOriginal] = string(orig)
		s.Spec.Selector = map[string]string{LabelCapture: id}
		for i := range s.Spec.Ports {
			s.Spec.Ports[i].TargetPort = intstr.FromInt32(m.cfg.ReversePortBase + int32(i))
		}
		_, err = svcs.Update(ctx, s, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("redirecting service: %w", err)
	}
	m.update(id, func(x *Capture) {
		x.WebAddr = net.JoinHostPort(podIP, strconv.Itoa(int(m.cfg.WebPort)))
		x.ControlAddr = net.JoinHostPort(podIP, strconv.Itoa(int(m.cfg.ControlPort)))
	})
	return nil
}

// restoreService returns the Service to its original state if Kproxy had redirected it.
func (m *Manager) restoreService(ctx context.Context, name, captureID string) error {
	svcs := m.cs.CoreV1().Services(m.ns)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		s, err := svcs.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		orig, err := decodeOriginal(s.Annotations[AnnotationOriginal])
		if err != nil {
			return fmt.Errorf("unreadable %s annotation: %w", AnnotationOriginal, err)
		}
		if orig == nil || (captureID != "" && orig.Capture != captureID) {
			return nil
		}
		s.Spec.Selector = orig.Selector
		// Keep what the API server assigns (e.g. nodePort) and restore only targetPort.
		for i := range s.Spec.Ports {
			if i < len(orig.Ports) {
				s.Spec.Ports[i].TargetPort = orig.Ports[i].TargetPort
			}
		}
		delete(s.Annotations, AnnotationOriginal)
		_, err = svcs.Update(ctx, s, metav1.UpdateOptions{})
		return err
	})
}

// teardownService restores the Service and deletes the mitmproxy pod and the shadow Service.
func (m *Manager) teardownService(ctx context.Context, c *Capture) error {
	if c.Service != "" {
		if err := m.restoreService(ctx, c.Service, c.ID); err != nil {
			return fmt.Errorf("restoring service %s: %w", c.Service, err)
		}
	}
	if c.MitmPod != "" {
		err := m.cs.CoreV1().Pods(m.ns).Delete(ctx, c.MitmPod, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting mitmproxy pod: %w", err)
		}
	}
	if c.ShadowService != "" {
		err := m.cs.CoreV1().Services(m.ns).Delete(ctx, c.ShadowService, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting shadow service: %w", err)
		}
	}
	return nil
}

// checkService checks that the mitmproxy pod is still alive. If not, it restores the Service
// right away so it is not left pointing at nothing.
func (m *Manager) checkService(ctx context.Context, c *Capture) string {
	p, err := m.cs.CoreV1().Pods(m.ns).Get(ctx, c.MitmPod, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return ""
	}
	if err == nil && p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
		return ""
	}
	if err := m.teardownService(ctx, c); err != nil {
		return "The mitmproxy pod disappeared and the service could not be restored: " + err.Error()
	}
	return "The mitmproxy pod disappeared; service " + c.Service + " was restored."
}

// restoreOrphanServices restores Services redirected by captures Kproxy no longer knows about.
func (m *Manager) restoreOrphanServices(ctx context.Context) {
	list, err := m.cs.CoreV1().Services(m.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		m.log.Warn("could not check services", "err", err)
		return
	}
	for _, s := range list.Items {
		orig, err := decodeOriginal(s.Annotations[AnnotationOriginal])
		if err != nil || orig == nil {
			continue
		}
		if c, ok := m.Get(orig.Capture); ok && c.Status.Active() {
			continue
		}
		m.log.Warn("redirected service without an active capture, restoring", "service", s.Name)
		cp := Capture{ID: orig.Capture, Mode: ModeService, Service: s.Name, MitmPod: mitmPodName(orig.Capture), ShadowService: shadowName(orig.Capture)}
		if err := m.teardownService(ctx, &cp); err != nil {
			m.log.Error("restoring service", "service", s.Name, "err", err)
		}
	}
}
