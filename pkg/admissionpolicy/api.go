package admissionpolicy

import (
	"context"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

type CustomNamespaceLister struct {
	dClient dclient.Interface
}

func (c *CustomNamespaceLister) List(selector labels.Selector) (ret []*corev1.Namespace, err error) {
	listOptions := metav1.ListOptions{}
	if selector != nil && !selector.Empty() {
		listOptions.LabelSelector = selector.String()
	}
	namespace, err := c.dClient.GetKubeClient().CoreV1().Namespaces().List(context.Background(), listOptions)
	if err != nil {
		return nil, err
	}
	namespaces := make([]*corev1.Namespace, 0, len(namespace.Items))
	for _, ns := range namespace.Items {
		nsCopy := ns
		namespaces = append(namespaces, &nsCopy)
	}
	return namespaces, nil
}

func (c *CustomNamespaceLister) Get(name string) (*corev1.Namespace, error) {
	return c.dClient.GetKubeClient().CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{})
}

// requestNamespaceLister reuses the supplied namespace or the first successful
// live lookup across policy matching, binding matching, and CEL evaluation.
type requestNamespaceLister struct {
	corev1listers.NamespaceLister
	namespace *corev1.Namespace
}

func (l *requestNamespaceLister) Get(name string) (*corev1.Namespace, error) {
	if l.namespace != nil && l.namespace.Name == name {
		return l.namespace, nil
	}
	namespace, err := l.NamespaceLister.Get(name)
	if err == nil {
		l.namespace = namespace
	}
	return namespace, err
}

func NewCustomNamespaceLister(dClient dclient.Interface) corev1listers.NamespaceLister {
	return &CustomNamespaceLister{
		dClient: dClient,
	}
}

func namespaceForEvaluation(name string, labelsByNamespace map[string]map[string]string, cached *corev1.Namespace) *corev1.Namespace {
	if name == "" {
		return nil
	}
	if cached != nil && cached.Name == name {
		return cached
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labelsByNamespace[name]}}
}
