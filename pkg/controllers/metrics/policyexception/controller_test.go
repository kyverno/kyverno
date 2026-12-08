package policyexception

import (
	"context"
	"sort"
	"testing"
	"time"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/metric"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeMetrics struct {
	info    []string
	expires map[string]int64
}

func (f *fakeMetrics) ObserveInfo(_ context.Context, _ metric.Observer, ns, name, kind, policy string) {
	f.info = append(f.info, ns+"/"+name+"|"+kind+"|"+policy)
}

func (f *fakeMetrics) ObserveExpiresAt(_ context.Context, _ metric.Observer, ns, name string, t time.Time) {
	f.expires[ns+"/"+name] = t.Unix()
}

func (f *fakeMetrics) RegisterCallback(metric.Callback) (metric.Registration, error) {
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
	return policiesv1alpha1.PolicyRef{Kind: kind, Name: name}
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
