package capture

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/anmaso/kproxy/internal/config"
)

const ns = "demo"

func testCfg() config.Config {
	return config.Config{
		Namespace: ns, MitmImage: "kproxy-mitm:test",
		ProxyPort: 15080, WebPort: 15081, ControlPort: 15082, ReversePortBase: 15100,
		MitmUID: 2307, DefaultOutboundPorts: []int32{80},
	}
}

func appPod(name, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": "web"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "web", Image: "nginx",
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
		}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func webService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.0.0.10",
			Selector:  map[string]string{"app": "web"},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP},
				{Name: "metrics", Port: 9090, TargetPort: intstr.FromInt32(9090), Protocol: corev1.ProtocolTCP},
			},
		},
	}
}

func webDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}},
	}
}

func newTestManager(t *testing.T, objs ...runtime.Object) (*Manager, *fake.Clientset) {
	t.Helper()
	cs := fake.NewSimpleClientset(objs...)
	m := NewManager(cs, testCfg(), &MemoryStore{})
	m.pollInterval = 10 * time.Millisecond
	m.startTimeout = 5 * time.Second
	return m, cs
}

func waitStatus(t *testing.T, m *Manager, id string, want Status) Capture {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, _ := m.Get(id)
		if c.Status == want {
			return c
		}
		if c.Status == StatusFailed && want != StatusFailed {
			t.Fatalf("capture failed: %s", c.Message)
		}
		time.Sleep(10 * time.Millisecond)
	}
	c, _ := m.Get(id)
	t.Fatalf("status %q, want %q (%s)", c.Status, want, c.Message)
	return c
}

func TestResolvePorts(t *testing.T) {
	m, _ := newTestManager(t, appPod("web-1", "10.1.0.5"), webService(), webDeployment())
	ctx := context.Background()

	// Deployment + container port: finds the Service that exposes it.
	r, err := resolve(ctx, m.cs, ns, CreateRequest{Kind: KindDeployment, Name: "web", Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	if r.pod.Name != "web-1" || r.podPort != 8080 || r.service == nil || r.servicePort != 80 {
		t.Fatalf("unexpected resolution: pod=%v podPort=%d svcPort=%d", r.pod.Name, r.podPort, r.servicePort)
	}

	// Service + Service port: translates the named targetPort into the container port.
	r, err = resolve(ctx, m.cs, ns, CreateRequest{Kind: KindService, Name: "web", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	if r.podPort != 8080 || r.servicePort != 80 {
		t.Fatalf("podPort=%d servicePort=%d", r.podPort, r.servicePort)
	}

	if _, err := resolve(ctx, m.cs, ns, CreateRequest{Kind: KindService, Name: "web", Port: 1234}); err == nil {
		t.Fatal("expected an error for a port the Service does not have")
	}
}

func TestServiceModeRedirectsAndRestores(t *testing.T) {
	m, cs := newTestManager(t, appPod("web-1", "10.1.0.5"), webService())
	ctx := context.Background()

	v, err := m.Create(ctx, CreateRequest{Kind: KindService, Name: "web", Port: 80, Mode: ModeService})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the kubelet starting the mitmproxy pod.
	go func() {
		for i := 0; i < 500; i++ {
			p, err := cs.CoreV1().Pods(ns).Get(ctx, mitmPodName(v.ID), metav1.GetOptions{})
			if err == nil {
				p.Status = appPod("x", "10.1.0.99").Status
				_, _ = cs.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	c := waitStatus(t, m, v.ID, StatusRunning)
	if c.WebAddr != "10.1.0.99:15081" {
		t.Fatalf("WebAddr = %q", c.WebAddr)
	}

	svc, _ := cs.CoreV1().Services(ns).Get(ctx, "web", metav1.GetOptions{})
	if svc.Spec.Selector[LabelCapture] != v.ID || len(svc.Spec.Selector) != 1 {
		t.Fatalf("selector not redirected: %v", svc.Spec.Selector)
	}
	if svc.Spec.Ports[0].TargetPort.IntVal != 15100 || svc.Spec.Ports[1].TargetPort.IntVal != 15101 {
		t.Fatalf("targetPorts: %v", svc.Spec.Ports)
	}
	shadow, err := cs.CoreV1().Services(ns).Get(ctx, shadowName(v.ID), metav1.GetOptions{})
	if err != nil || shadow.Spec.Selector["app"] != "web" {
		t.Fatalf("shadow service: %v %v", shadow, err)
	}
	pod, _ := cs.CoreV1().Pods(ns).Get(ctx, mitmPodName(v.ID), metav1.GetOptions{})
	var modes string
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == "KPROXY_REVERSE_MODES" {
			modes = e.Value
		}
	}
	want := "reverse:http://kproxy-" + v.ID + "-orig.demo.svc:80@15100,reverse:tcp://kproxy-" + v.ID + "-orig.demo.svc:9090@15101"
	if modes != want {
		t.Fatalf("modes:\n%s\nwant\n%s", modes, want)
	}

	// The same Service cannot be captured twice.
	if _, err := m.Create(ctx, CreateRequest{Kind: KindService, Name: "web", Port: 80, Mode: ModeService}); err == nil {
		t.Fatal("expected an error for a duplicate capture")
	}

	if err := m.Delete(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	svc, _ = cs.CoreV1().Services(ns).Get(ctx, "web", metav1.GetOptions{})
	if svc.Spec.Selector["app"] != "web" || svc.Spec.Ports[0].TargetPort.StrVal != "http" || svc.Spec.Ports[1].TargetPort.IntVal != 9090 {
		t.Fatalf("service not restored: %+v", svc.Spec)
	}
	if _, ok := svc.Annotations[AnnotationOriginal]; ok {
		t.Fatal("the annotation is still on the service")
	}
	if _, err := cs.CoreV1().Pods(ns).Get(ctx, mitmPodName(v.ID), metav1.GetOptions{}); err == nil {
		t.Fatal("the mitmproxy pod still exists")
	}
	if _, err := cs.CoreV1().Services(ns).Get(ctx, shadowName(v.ID), metav1.GetOptions{}); err == nil {
		t.Fatal("the shadow service still exists")
	}
}

func TestRestoreOrphanServiceOnLoad(t *testing.T) {
	svc := webService()
	svc.Annotations = map[string]string{AnnotationOriginal: `{"capture":"abc123","selector":{"app":"web"},"ports":[{"name":"http","port":80,"targetPort":"http","protocol":"TCP"},{"name":"metrics","port":9090,"targetPort":9090,"protocol":"TCP"}]}`}
	svc.Spec.Selector = map[string]string{LabelCapture: "abc123"}
	m, cs := newTestManager(t, svc)
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := cs.CoreV1().Services(ns).Get(context.Background(), "web", metav1.GetOptions{})
	if got.Spec.Selector["app"] != "web" || got.Annotations[AnnotationOriginal] != "" {
		t.Fatalf("orphan service not restored: %+v", got)
	}
}

// fakeAgent simulates the agent's control port.
func fakeAgent(t *testing.T) (port int32, stopped *atomic.Bool) {
	t.Helper()
	stopped = &atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			w.WriteHeader(200)
		case r.URL.Path == "/stop" && r.Header.Get("X-Kproxy-Token") != "":
			stopped.Store(true)
			w.WriteHeader(200)
		default:
			w.WriteHeader(403)
		}
	}))
	t.Cleanup(srv.Close)
	_, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	n, _ := strconv.Atoi(p)
	return int32(n), stopped
}

func TestEphemeralMode(t *testing.T) {
	port, stopped := fakeAgent(t)
	m, cs := newTestManager(t, appPod("web-1", "127.0.0.1"), webService(), webDeployment())
	m.cfg.ControlPort = port
	ctx := context.Background()

	v, err := m.Create(ctx, CreateRequest{Kind: KindDeployment, Name: "web", Port: 8080, OutboundPorts: []int32{80, 8081}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Mode != ModeEphemeral {
		t.Fatalf("mode %s", v.Mode)
	}
	// Simulate the kubelet starting the ephemeral container.
	go func() {
		for i := 0; i < 500; i++ {
			p, _ := cs.CoreV1().Pods(ns).Get(ctx, "web-1", metav1.GetOptions{})
			if len(p.Spec.EphemeralContainers) == 1 {
				p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
					Name: p.Spec.EphemeralContainers[0].Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}}
				_, _ = cs.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	c := waitStatus(t, m, v.ID, StatusRunning)
	if c.WebAddr != "127.0.0.1:15081" {
		t.Fatalf("WebAddr = %q", c.WebAddr)
	}
	p, _ := cs.CoreV1().Pods(ns).Get(ctx, "web-1", metav1.GetOptions{})
	ec := p.Spec.EphemeralContainers[0]
	env := map[string]string{}
	for _, e := range ec.Env {
		env[e.Name] = e.Value
	}
	if env["KPROXY_INBOUND_PORTS"] != "8080" || env["KPROXY_OUTBOUND_PORTS"] != "80,8081" || env["KPROXY_MODE"] != "transparent" {
		t.Fatalf("unexpected env: %v", env)
	}
	if caps := ec.SecurityContext.Capabilities.Add; len(caps) == 0 || caps[0] != "NET_ADMIN" {
		t.Fatalf("missing capabilities: %v", caps)
	}

	if err := m.Delete(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if !stopped.Load() {
		t.Fatal("the agent was not asked to stop")
	}
}

func TestAutoFallsBackToService(t *testing.T) {
	// The control port accepts connections but never answers, like an unreachable IP:
	// the fallback must not wait for the HTTP timeout on an agent that already exited.
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hang.Close)
	_, hp, _ := net.SplitHostPort(strings.TrimPrefix(hang.URL, "http://"))
	hport, _ := strconv.Atoi(hp)
	m, cs := newTestManager(t, appPod("web-1", "127.0.0.1"), webService(), webDeployment())
	m.cfg.ControlPort = int32(hport)
	ctx := context.Background()
	v, err := m.Create(ctx, CreateRequest{Kind: KindDeployment, Name: "web", Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		// The ephemeral container exits right away, as if NET_ADMIN were missing.
		for i := 0; i < 500; i++ {
			p, _ := cs.CoreV1().Pods(ns).Get(ctx, "web-1", metav1.GetOptions{})
			if len(p.Spec.EphemeralContainers) == 1 {
				p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
					Name:  p.Spec.EphemeralContainers[0].Name,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Message: "missing NET_ADMIN"}},
				}}
				_, _ = cs.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{})
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		for i := 0; i < 500; i++ {
			p, err := cs.CoreV1().Pods(ns).Get(ctx, mitmPodName(v.ID), metav1.GetOptions{})
			if err == nil {
				p.Status = appPod("x", "10.1.0.99").Status
				_, _ = cs.CoreV1().Pods(ns).UpdateStatus(ctx, p, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	c := waitStatus(t, m, v.ID, StatusRunning)
	if c.Mode != ModeService || !strings.Contains(c.Message, "NET_ADMIN") {
		t.Fatalf("mode=%s message=%q", c.Mode, c.Message)
	}
	if err := m.Delete(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
}

func TestListTargetsHidesKproxyObjects(t *testing.T) {
	own := appPod("kproxy-abc-mitm", "10.1.0.9")
	own.Labels = map[string]string{LabelManagedBy: ManagedByValue}
	m, _ := newTestManager(t, appPod("web-1", "10.1.0.5"), own, webService(), webDeployment())
	tg, err := ListTargets(context.Background(), m.cs, ns)
	if err != nil {
		t.Fatal(err)
	}
	if len(tg.Pods) != 1 || tg.Pods[0].Name != "web-1" {
		t.Fatalf("pods: %+v", tg.Pods)
	}
	if len(tg.Services) != 1 || len(tg.Services[0].Pods) != 1 || len(tg.Deployments) != 1 {
		t.Fatalf("targets: %+v", tg)
	}
}
