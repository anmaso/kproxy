package capture

import (
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Store guarda las capturas para que sobrevivan a un reinicio de Kproxy.
type Store interface {
	Load(ctx context.Context) ([]*Capture, error)
	Save(ctx context.Context, captures []*Capture) error
}

// ConfigMapStore guarda las capturas en un ConfigMap del namespace.
type ConfigMapStore struct {
	cs   kubernetes.Interface
	ns   string
	name string
}

const storeKey = "captures.json"

// NewConfigMapStore crea un Store respaldado por el ConfigMap ns/name.
func NewConfigMapStore(cs kubernetes.Interface, ns, name string) *ConfigMapStore {
	return &ConfigMapStore{cs: cs, ns: ns, name: name}
}

// Load lee las capturas guardadas. Un ConfigMap inexistente equivale a ninguna captura.
func (s *ConfigMapStore) Load(ctx context.Context) ([]*Capture, error) {
	cm, err := s.cs.CoreV1().ConfigMaps(s.ns).Get(ctx, s.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Capture
	if raw := cm.Data[storeKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Save escribe todas las capturas.
func (s *ConfigMapStore) Save(ctx context.Context, captures []*Capture) error {
	raw, err := json.Marshal(captures)
	if err != nil {
		return err
	}
	cms := s.cs.CoreV1().ConfigMaps(s.ns)
	cm, err := cms.Get(ctx, s.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: s.name, Labels: map[string]string{LabelManagedBy: ManagedByValue}},
			Data:       map[string]string{storeKey: string(raw)},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[storeKey] = string(raw)
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

// MemoryStore es un Store en memoria, útil para pruebas.
type MemoryStore struct{ data []byte }

func (m *MemoryStore) Load(context.Context) ([]*Capture, error) {
	var out []*Capture
	if len(m.data) == 0 {
		return nil, nil
	}
	return out, json.Unmarshal(m.data, &out)
}

func (m *MemoryStore) Save(_ context.Context, c []*Capture) error {
	b, err := json.Marshal(c)
	m.data = b
	return err
}
