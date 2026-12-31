package main

import (
	"testing"

	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
)

func TestBackgroundExceptions(t *testing.T) {
	policies := kyvernoinformer.NewSharedInformerFactory(nil, 0).Policies().V1beta1()
	for _, tc := range []struct {
		name      string
		enabled   bool
		namespace string
		wantScope string
	}{
		{"disabled unset", false, "", ""},
		{"disabled wildcard", false, "*", ""},
		{"disabled central", false, "kyverno", ""},
		{"enabled unset", true, "", ""},
		{"enabled wildcard", true, "*", "*"},
		{"enabled central", true, "kyverno", "kyverno"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			informer, scope := backgroundExceptions(policies, tc.enabled, tc.namespace)
			if scope != tc.wantScope || (informer != nil) != (tc.wantScope != "") {
				t.Fatalf("got scope %q, informer present %t; want scope %q, informer present %t", scope, informer != nil, tc.wantScope, tc.wantScope != "")
			}
		})
	}
}
