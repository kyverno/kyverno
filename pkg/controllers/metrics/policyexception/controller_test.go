package policyexception

import (
	"context"
	"sort"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

type fakeMetrics struct {
	registered int
	info       []string
	expires    map[string]int64
}

func (f *fakeMetrics) ObserveInfo(_ context.Context, _ metric.Observer, ns, name, kind, policy string) {
	f.info = append(f.info, ns+"/"+name+"|"+kind+"|"+policy)
}

func (f *fakeMetrics) ObserveExpiresAt(_ context.Context, _ metric.Observer, ns, name string, t time.Time) {
	f.expires[ns+"/"+name] = t.Unix()
}

func (f *fakeMetrics) RegisterCallback(metric.Callback) (metric.Registration, error) {
	f.registered++
	return nil, nil
}

func polex(ns, name string, expires *time.Time, refs ...policiesv1beta1.PolicyRef) *policiesv1beta1.PolicyException {
	p := &policiesv1beta1.PolicyException{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	p.Spec.PolicyRefs = refs
	if expires != nil {
		p.Spec.ExpiresAt = &metav1.Time{Time: *expires}
	}
	return p
}

func ref(kind, name string) policiesv1beta1.PolicyRef {
	return policiesv1beta1.PolicyRef{Kind: kind, Name: name}
}

func TestCollect(t *testing.T) {
	t.Parallel()
	exp := time.Unix(1893456000, 0)
	all := func(string) bool { return true }
	tests := []struct {
		name       string
		exceptions []*policiesv1beta1.PolicyException
		check      func(string) bool
		wantInfo   []string
		wantExpire map[string]int64
	}{{
		name:       "multiple exceptions and refs",
		exceptions: []*policiesv1beta1.PolicyException{polex("a", "e1", &exp, ref("ValidatingPolicy", "p1"), ref("MutatingPolicy", "p2")), polex("b", "e2", nil, ref("ValidatingPolicy", "p1"))},
		check:      all,
		wantInfo:   []string{"a/e1|MutatingPolicy|p2", "a/e1|ValidatingPolicy|p1", "b/e2|ValidatingPolicy|p1"},
		wantExpire: map[string]int64{"a/e1": exp.Unix()},
	}, {
		name:       "duplicate refs emit one series",
		exceptions: []*policiesv1beta1.PolicyException{polex("a", "e1", nil, ref("ValidatingPolicy", "p1"), ref("ValidatingPolicy", "p1"))},
		check:      all,
		wantInfo:   []string{"a/e1|ValidatingPolicy|p1"},
		wantExpire: map[string]int64{},
	}, {
		name:       "no refs emits an empty-label series",
		exceptions: []*policiesv1beta1.PolicyException{polex("a", "e1", nil)},
		check:      all,
		wantInfo:   []string{"a/e1||"},
		wantExpire: map[string]int64{},
	}, {
		name:       "excluded namespace emits nothing",
		exceptions: []*policiesv1beta1.PolicyException{polex("skip", "e1", &exp, ref("ValidatingPolicy", "p1")), polex("keep", "e2", nil, ref("ValidatingPolicy", "p1"))},
		check:      func(ns string) bool { return ns != "skip" },
		wantInfo:   []string{"keep/e2|ValidatingPolicy|p1"},
		wantExpire: map[string]int64{},
	}, {
		name:       "empty list emits nothing",
		check:      all,
		wantExpire: map[string]int64{},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeMetrics{expires: map[string]int64{}}
			collect(context.Background(), nil, f, tt.exceptions, tt.check)
			sort.Strings(f.info)
			assert.Equal(t, tt.wantInfo, f.info)
			assert.Equal(t, tt.wantExpire, f.expires)
		})
	}
}

func TestHasPolicyExceptions(t *testing.T) {
	t.Parallel()
	gv := policiesv1beta1.SchemeGroupVersion.String()
	tests := []struct {
		name      string
		resources []*metav1.APIResourceList
		reactErr  error
		want      bool
	}{
		{"served", []*metav1.APIResourceList{{GroupVersion: gv, APIResources: []metav1.APIResource{{Name: "policyexceptions"}}}}, nil, true},
		{"group version without the resource", []*metav1.APIResourceList{{GroupVersion: gv, APIResources: []metav1.APIResource{{Name: "validatingpolicies"}}}}, nil, false},
		{"crd absent", nil, nil, false},
		{"discovery error", nil, apierrors.NewServiceUnavailable("down"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fd := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: tt.resources}}
			if tt.reactErr != nil {
				fd.AddReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.reactErr
				})
			}
			assert.Equal(t, tt.want, hasPolicyExceptions(fd, time.Second))
		})
	}
}

type blockingDiscovery struct {
	discovery.ServerResourcesInterfaceWithContext
	cancelled chan struct{}
}

func (b *blockingDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, _ string) (*metav1.APIResourceList, error) {
	<-ctx.Done()
	close(b.cancelled)
	return nil, ctx.Err()
}

func TestHasPolicyExceptions_Timeout(t *testing.T) {
	t.Parallel()
	b := &blockingDiscovery{cancelled: make(chan struct{})}
	assert.False(t, hasPolicyExceptions(b, 50*time.Millisecond))
	select {
	case <-b.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery request was not cancelled")
	}
}

type fakeInformer struct {
	policiesv1beta1informers.PolicyExceptionInformer
	listerCalls int
}

func (f *fakeInformer) Lister() policiesv1beta1listers.PolicyExceptionLister {
	f.listerCalls++
	return nil
}

type errDiscovery struct {
	discovery.ServerResourcesInterfaceWithContext
	list *metav1.APIResourceList
	err  error
}

func (d *errDiscovery) ServerResourcesForGroupVersionWithContext(context.Context, string) (*metav1.APIResourceList, error) {
	return d.list, d.err
}

func TestNewController(t *testing.T) {
	t.Parallel()
	gv := policiesv1beta1.SchemeGroupVersion.String()
	tests := []struct {
		name string
		d    *errDiscovery
		want int
	}{
		{"served", &errDiscovery{list: &metav1.APIResourceList{GroupVersion: gv, APIResources: []metav1.APIResource{{Name: "policyexceptions"}}}}, 1},
		{"resource absent in served group version", &errDiscovery{list: &metav1.APIResourceList{GroupVersion: gv, APIResources: []metav1.APIResource{{Name: "validatingpolicies"}}}}, 0},
		{"discovery not found", &errDiscovery{err: apierrors.NewNotFound(schema.GroupResource{Resource: "policyexceptions"}, "")}, 0},
		{"discovery error", &errDiscovery{err: apierrors.NewServiceUnavailable("down")}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inf := &fakeInformer{}
			m := &fakeMetrics{}
			newController(tt.d, inf, m, nil)
			assert.Equal(t, tt.want, inf.listerCalls)
			assert.Equal(t, tt.want, m.registered)
		})
	}
}
