package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
)

type Provider interface {
	Get(context.Context, string) (Policy, error)
}

type fetchProvider struct {
	compiler    compiler.Compiler
	gpolLister  policiesv1beta1listers.GeneratingPolicyLister
	ngpolLister policiesv1beta1listers.NamespacedGeneratingPolicyLister
	polexLister engine.PolicyExceptionLister
}

func NewFetchProvider(
	compiler compiler.Compiler,
	gpolLister policiesv1beta1listers.GeneratingPolicyLister,
	ngpolLister policiesv1beta1listers.NamespacedGeneratingPolicyLister,
	polexLister engine.PolicyExceptionLister,
	polexEnabled bool,
) *fetchProvider {
	fp := &fetchProvider{
		compiler:    compiler,
		gpolLister:  gpolLister,
		ngpolLister: ngpolLister,
	}

	if polexEnabled {
		fp.polexLister = polexLister
	}
	return fp
}

func (fp *fetchProvider) Get(ctx context.Context, name string) (Policy, error) {
	var policy policiesv1beta1.GeneratingPolicyLike
	var err error

	// Check if the name contains a namespace (format: "namespace/policy-name")
	parts := strings.Split(name, "/")
	if len(parts) == 2 {
		// Namespaced policy
		namespace, policyName := parts[0], parts[1]
		policy, err = fp.ngpolLister.NamespacedGeneratingPolicies(namespace).Get(policyName)
		if err != nil {
			return Policy{}, fmt.Errorf("namespaced generating policy %s/%s not found: %w", namespace, policyName, err)
		}
	} else {
		// Cluster-scoped policy
		policy, err = fp.gpolLister.Get(name)
		if err != nil {
			return Policy{}, fmt.Errorf("generating policy %s not found: %w", name, err)
		}
	}
	var matchedExceptions []*policiesv1beta1.PolicyException
	if fp.polexLister != nil {
		matchedExceptions, err = fp.polexLister.ListForPolicy(policy.GetKind(), policy.GetName(), policy.GetNamespace())
		if err != nil {
			return Policy{}, err
		}
	}
	compiled, errList := fp.compiler.Compile(policy, matchedExceptions)
	if errList != nil {
		return Policy{}, errList.ToAggregate()
	}

	return Policy{
		Policy:         policy,
		Exceptions:     matchedExceptions,
		CompiledPolicy: compiled,
	}, nil
}

// HasExceptions reports whether any PolicyException currently applies to name using only
// in-memory informer listers, without recompiling CEL programs.
func (fp *fetchProvider) HasExceptions(name string) (bool, error) {
	if fp == nil || fp.polexLister == nil {
		return false, nil
	}
	var (
		policy       policiesv1beta1.GeneratingPolicyLike
		fallbackKind string
		err          error
	)
	if parts := strings.Split(name, "/"); len(parts) == 2 {
		fallbackKind = "NamespacedGeneratingPolicy"
		policy, err = fp.ngpolLister.NamespacedGeneratingPolicies(parts[0]).Get(parts[1])
	} else {
		fallbackKind = "GeneratingPolicy"
		policy, err = fp.gpolLister.Get(name)
	}
	if err != nil {
		return false, err
	}
	kind := policy.GetKind()
	if kind == "" {
		kind = fallbackKind
	}
	matched, err := fp.polexLister.ListForPolicy(kind, policy.GetName(), policy.GetNamespace())
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(matched, func(ex *policiesv1beta1.PolicyException) bool {
		return ex != nil && !ex.IsExpired()
	}), nil
}
