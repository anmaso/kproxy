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

// originalService es lo que Kproxy cambia del Service y guarda en una anotación para restaurarlo.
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

// reverseModes devuelve un modo de mitmproxy por cada puerto del Service.
//
// El puerto elegido se captura como HTTP; el resto se reenvía como TCP sin inspeccionar,
// para que el Service siga funcionando entero mientras apunta a mitmproxy.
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

// mitmPod construye el pod de mitmproxy en modo reverse proxy. Cumple Pod Security "restricted".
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

// startService crea el Service sombra y el pod de mitmproxy, y después redirige el Service.
func (m *Manager) startService(ctx context.Context, id string) error {
	c, _ := m.Get(id)
	svcs := m.cs.CoreV1().Services(m.ns)
	svc, err := svcs.Get(ctx, c.Service, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("leyendo el service: %w", err)
	}
	if svc.Annotations[AnnotationOriginal] != "" {
		return fmt.Errorf("el service %s ya está redirigido por Kproxy", svc.Name)
	}
	if len(svc.Spec.Selector) == 0 {
		return fmt.Errorf("el service %s no tiene selector", svc.Name)
	}
	if svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("el service %s es headless; el modo Service no lo admite", svc.Name)
	}
	for _, p := range svc.Spec.Ports {
		if p.Protocol != "" && p.Protocol != corev1.ProtocolTCP {
			return fmt.Errorf("el service %s tiene puertos %s; el modo Service solo admite TCP", svc.Name, p.Protocol)
		}
	}

	c.ShadowService, c.MitmPod = shadowName(id), mitmPodName(id)
	m.update(id, func(x *Capture) { x.ShadowService, x.MitmPod = c.ShadowService, c.MitmPod })

	// 1. Service sombra con el selector original, para que mitmproxy llegue a los pods de verdad.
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
		return fmt.Errorf("creando el service sombra: %w", err)
	}

	// 2. Pod de mitmproxy.
	modes := m.reverseModes(m.ns, c.ShadowService, svc.Spec.Ports, c.ServicePort)
	pods := m.cs.CoreV1().Pods(m.ns)
	if _, err := pods.Create(ctx, m.mitmPod(&c, modes, svc.Spec.Ports), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creando el pod de mitmproxy: %w", err)
	}
	var podIP string
	err = m.waitFor(ctx, func() (bool, error) {
		p, err := pods.Get(ctx, c.MitmPod, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		for _, cs := range p.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName") {
				return false, fmt.Errorf("no se pudo descargar la imagen %s: %s", m.cfg.MitmImage, w.Reason)
			}
			if cs.LastTerminationState.Terminated != nil || cs.State.Terminated != nil {
				return false, fmt.Errorf("el pod de mitmproxy terminó con error")
			}
		}
		if p.Status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("el pod de mitmproxy falló")
		}
		podIP = p.Status.PodIP
		return podReady(p) && podIP != "", nil
	})
	if err != nil {
		return err
	}

	// 3. Redirigir el Service al pod de mitmproxy, guardando su estado original.
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		s, err := svcs.Get(ctx, c.Service, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if s.Annotations[AnnotationOriginal] != "" {
			return fmt.Errorf("el service %s ya está redirigido por Kproxy", s.Name)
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
		return fmt.Errorf("redirigiendo el service: %w", err)
	}
	m.update(id, func(x *Capture) {
		x.WebAddr = net.JoinHostPort(podIP, strconv.Itoa(int(m.cfg.WebPort)))
		x.ControlAddr = net.JoinHostPort(podIP, strconv.Itoa(int(m.cfg.ControlPort)))
	})
	return nil
}

// restoreService devuelve el Service a su estado original si Kproxy lo había redirigido.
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
			return fmt.Errorf("anotación %s ilegible: %w", AnnotationOriginal, err)
		}
		if orig == nil || (captureID != "" && orig.Capture != captureID) {
			return nil
		}
		s.Spec.Selector = orig.Selector
		// Conservar lo que el API server asigna (p. ej. nodePort) y restaurar solo targetPort.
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

// teardownService restaura el Service y borra el pod de mitmproxy y el Service sombra.
func (m *Manager) teardownService(ctx context.Context, c *Capture) error {
	if c.Service != "" {
		if err := m.restoreService(ctx, c.Service, c.ID); err != nil {
			return fmt.Errorf("restaurando el service %s: %w", c.Service, err)
		}
	}
	if c.MitmPod != "" {
		err := m.cs.CoreV1().Pods(m.ns).Delete(ctx, c.MitmPod, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("borrando el pod de mitmproxy: %w", err)
		}
	}
	if c.ShadowService != "" {
		err := m.cs.CoreV1().Services(m.ns).Delete(ctx, c.ShadowService, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("borrando el service sombra: %w", err)
		}
	}
	return nil
}

// checkService comprueba que el pod de mitmproxy sigue vivo. Si no, restaura el Service
// enseguida para no dejarlo apuntando a nada.
func (m *Manager) checkService(ctx context.Context, c *Capture) string {
	p, err := m.cs.CoreV1().Pods(m.ns).Get(ctx, c.MitmPod, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return ""
	}
	if err == nil && p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
		return ""
	}
	if err := m.teardownService(ctx, c); err != nil {
		return "El pod de mitmproxy desapareció y no se pudo restaurar el service: " + err.Error()
	}
	return "El pod de mitmproxy desapareció; el service " + c.Service + " se restauró."
}

// restoreOrphanServices restaura los Services redirigidos por capturas que Kproxy ya no conoce.
func (m *Manager) restoreOrphanServices(ctx context.Context) {
	list, err := m.cs.CoreV1().Services(m.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		m.log.Warn("no se pudieron revisar los services", "err", err)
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
		m.log.Warn("service redirigido sin captura activa, restaurando", "service", s.Name)
		cp := Capture{ID: orig.Capture, Mode: ModeService, Service: s.Name, MitmPod: mitmPodName(orig.Capture), ShadowService: shadowName(orig.Capture)}
		if err := m.teardownService(ctx, &cp); err != nil {
			m.log.Error("restaurando service", "service", s.Name, "err", err)
		}
	}
}
