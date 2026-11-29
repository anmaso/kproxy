package capture

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

// PortInfo es un puerto de contenedor.
type PortInfo struct {
	Name      string `json:"name,omitempty"`
	Port      int32  `json:"port"`
	Container string `json:"container,omitempty"`
}

// PodInfo describe un pod que se puede observar.
type PodInfo struct {
	Name  string     `json:"name"`
	Ready bool       `json:"ready"`
	Phase string     `json:"phase"`
	Ports []PortInfo `json:"ports"`
}

// WorkloadInfo describe un Deployment.
type WorkloadInfo struct {
	Name string   `json:"name"`
	Pods []string `json:"pods"`
}

// ServicePortInfo describe un puerto de Service.
type ServicePortInfo struct {
	Name       string `json:"name,omitempty"`
	Port       int32  `json:"port"`
	TargetPort string `json:"targetPort"`
	Protocol   string `json:"protocol"`
}

// ServiceInfo describe un Service.
type ServiceInfo struct {
	Name  string            `json:"name"`
	Ports []ServicePortInfo `json:"ports"`
	Pods  []string          `json:"pods"`
}

// Targets es todo lo que se puede observar en el namespace.
type Targets struct {
	Namespace   string         `json:"namespace"`
	Pods        []PodInfo      `json:"pods"`
	Deployments []WorkloadInfo `json:"deployments"`
	Services    []ServiceInfo  `json:"services"`
}

// isOwn indica si un objeto es de Kproxy (el propio control plane o algo que creó).
func isOwn(l map[string]string) bool {
	return l[LabelManagedBy] == ManagedByValue || l["app.kubernetes.io/name"] == "kproxy"
}

// ListTargets devuelve pods, Deployments y Services observables del namespace.
func ListTargets(ctx context.Context, cs kubernetes.Interface, ns string) (*Targets, error) {
	pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listando pods: %w", err)
	}
	t := &Targets{Namespace: ns, Pods: []PodInfo{}, Deployments: []WorkloadInfo{}, Services: []ServiceInfo{}}
	var live []corev1.Pod
	for _, p := range pods.Items {
		if isOwn(p.Labels) || p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		live = append(live, p)
		info := PodInfo{Name: p.Name, Ready: podReady(&p), Phase: string(p.Status.Phase), Ports: []PortInfo{}}
		for _, c := range p.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.Protocol == "" || cp.Protocol == corev1.ProtocolTCP {
					info.Ports = append(info.Ports, PortInfo{Name: cp.Name, Port: cp.ContainerPort, Container: c.Name})
				}
			}
		}
		t.Pods = append(t.Pods, info)
	}
	podsFor := func(sel labels.Selector) []string {
		out := []string{}
		if sel.Empty() {
			return out
		}
		for _, p := range live {
			if sel.Matches(labels.Set(p.Labels)) {
				out = append(out, p.Name)
			}
		}
		return out
	}

	deps, err := cs.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listando deployments: %w", err)
	}
	for _, d := range deps.Items {
		if isOwn(d.Labels) || d.Spec.Selector == nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil {
			continue
		}
		t.Deployments = append(t.Deployments, WorkloadInfo{Name: d.Name, Pods: podsFor(sel)})
	}

	svcs, err := cs.CoreV1().Services(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listando services: %w", err)
	}
	for _, s := range svcs.Items {
		if isOwn(s.Labels) || len(s.Spec.Selector) == 0 && s.Annotations[AnnotationOriginal] == "" {
			continue
		}
		info := ServiceInfo{Name: s.Name, Ports: []ServicePortInfo{}}
		selector := s.Spec.Selector
		if orig, err := decodeOriginal(s.Annotations[AnnotationOriginal]); err == nil && orig != nil {
			selector = orig.Selector
			info.Ports = servicePorts(orig.Ports)
		} else {
			info.Ports = servicePorts(s.Spec.Ports)
		}
		info.Pods = podsFor(labels.SelectorFromSet(selector))
		t.Services = append(t.Services, info)
	}

	sort.Slice(t.Pods, func(i, j int) bool { return t.Pods[i].Name < t.Pods[j].Name })
	sort.Slice(t.Deployments, func(i, j int) bool { return t.Deployments[i].Name < t.Deployments[j].Name })
	sort.Slice(t.Services, func(i, j int) bool { return t.Services[i].Name < t.Services[j].Name })
	return t, nil
}

func servicePorts(ports []corev1.ServicePort) []ServicePortInfo {
	out := []ServicePortInfo{}
	for _, p := range ports {
		tp := p.TargetPort.String()
		if p.TargetPort.Type == intstr.Int && p.TargetPort.IntVal == 0 {
			tp = fmt.Sprint(p.Port)
		}
		out = append(out, ServicePortInfo{Name: p.Name, Port: p.Port, TargetPort: tp, Protocol: string(p.Protocol)})
	}
	return out
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// resolveTargetPort traduce el targetPort de un Service al puerto numérico del pod.
func resolveTargetPort(sp corev1.ServicePort, pod *corev1.Pod) (int32, bool) {
	switch {
	case sp.TargetPort.Type == intstr.Int && sp.TargetPort.IntVal == 0:
		return sp.Port, true
	case sp.TargetPort.Type == intstr.Int:
		return sp.TargetPort.IntVal, true
	}
	if pod == nil {
		return 0, false
	}
	for _, c := range pod.Spec.Containers {
		for _, cp := range c.Ports {
			if cp.Name == sp.TargetPort.StrVal {
				return cp.ContainerPort, true
			}
		}
	}
	return 0, false
}

// resolved es el resultado de resolver lo que pidió el usuario.
type resolved struct {
	pod         *corev1.Pod
	podPort     int32
	service     *corev1.Service
	servicePort int32
}

// resolve encuentra el pod, el Service y los puertos para una petición.
//
// El puerto que da el usuario puede ser el del contenedor o el del Service: se aceptan los dos.
func resolve(ctx context.Context, cs kubernetes.Interface, ns string, req CreateRequest) (*resolved, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("falta el nombre del objetivo")
	}
	if req.Port <= 0 || req.Port > 65535 {
		return nil, fmt.Errorf("puerto inválido: %d", req.Port)
	}
	r := &resolved{}
	var candidates []corev1.Pod
	switch req.Kind {
	case KindPod:
		p, err := cs.CoreV1().Pods(ns).Get(ctx, req.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("pod %q: %w", req.Name, err)
		}
		candidates = []corev1.Pod{*p}
	case KindDeployment:
		d, err := cs.AppsV1().Deployments(ns).Get(ctx, req.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("deployment %q: %w", req.Name, err)
		}
		sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil {
			return nil, err
		}
		pl, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
		if err != nil {
			return nil, err
		}
		candidates = pl.Items
	case KindService:
		s, err := cs.CoreV1().Services(ns).Get(ctx, req.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", req.Name, err)
		}
		r.service = s
		selector := s.Spec.Selector
		if orig, _ := decodeOriginal(s.Annotations[AnnotationOriginal]); orig != nil {
			selector = orig.Selector
		}
		if len(selector) > 0 {
			pl, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selector).String()})
			if err != nil {
				return nil, err
			}
			candidates = pl.Items
		}
	default:
		return nil, fmt.Errorf("tipo de objetivo desconocido: %q", req.Kind)
	}

	r.pod = pickPod(candidates, req.Pod)
	if req.Pod != "" && r.pod == nil {
		return nil, fmt.Errorf("el pod %q no pertenece a %s/%s", req.Pod, req.Kind, req.Name)
	}

	// Buscar un Service que exponga el pod (para el modo Service o la alternativa del modo auto).
	if r.service == nil && r.pod != nil {
		svcs, err := cs.CoreV1().Services(ns).List(ctx, metav1.ListOptions{})
		if err == nil {
			for i := range svcs.Items {
				s := &svcs.Items[i]
				if isOwn(s.Labels) || len(s.Spec.Selector) == 0 {
					continue
				}
				if !labels.SelectorFromSet(s.Spec.Selector).Matches(labels.Set(r.pod.Labels)) {
					continue
				}
				for _, sp := range s.Spec.Ports {
					if tp, ok := resolveTargetPort(sp, r.pod); ok && tp == req.Port {
						r.service, r.servicePort, r.podPort = s, sp.Port, req.Port
						break
					}
				}
				if r.service != nil {
					break
				}
			}
		}
	}

	if r.service != nil && r.servicePort == 0 {
		ports := r.service.Spec.Ports
		if orig, _ := decodeOriginal(r.service.Annotations[AnnotationOriginal]); orig != nil {
			ports = orig.Ports
		}
		for _, sp := range ports {
			tp, ok := resolveTargetPort(sp, r.pod)
			if sp.Port == req.Port || (ok && tp == req.Port) {
				r.servicePort = sp.Port
				if ok {
					r.podPort = tp
				}
				break
			}
		}
		if r.servicePort == 0 {
			return nil, fmt.Errorf("el service %q no tiene el puerto %d", r.service.Name, req.Port)
		}
	}
	if r.podPort == 0 && req.Kind != KindService {
		r.podPort = req.Port
	}
	return r, nil
}

// pickPod elige el pod pedido o, si no se pidió ninguno, el primero listo.
func pickPod(pods []corev1.Pod, want string) *corev1.Pod {
	var fallback *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || isOwn(p.Labels) {
			continue
		}
		if want != "" {
			if p.Name == want {
				return p
			}
			continue
		}
		if p.Status.Phase == corev1.PodRunning && podReady(p) {
			return p
		}
		if fallback == nil && p.Status.Phase == corev1.PodRunning {
			fallback = p
		}
	}
	return fallback
}
