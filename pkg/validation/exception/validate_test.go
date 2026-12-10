package exception

import (
	"context"
	"encoding/json"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/logging"
	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_Validate(t *testing.T) {
	type args struct {
		opts     ValidationOptions
		resource []byte
	}
	tc := []struct {
		name string
		args args
		want int
	}{
		{
			name: "PolicyExceptions disabled.",
			args: args{
				opts: ValidationOptions{
					Enabled:   false,
					Namespace: "kyverno",
				},
				resource: []byte(`{"apiVersion":"kyverno.io/v2","kind":"PolicyException","metadata":{"name":"enforce-label-exception","namespace":"delta"},"spec":{"exceptions":[{"policyName":"enforce-label","ruleNames":["enforce-label"]}],"match":{"any":[{"resources":{"kinds":["Pod"]}}]}}}`),
			},
			want: 1,
		},
		{
			name: "PolicyExceptions enabled. Defined namespace doesn't match namespace passed.",
			args: args{
				opts: ValidationOptions{
					Enabled:   true,
					Namespace: "kyverno",
				},
				resource: []byte(`{"apiVersion":"kyverno.io/v2","kind":"PolicyException","metadata":{"name":"enforce-label-exception","namespace":"delta"},"spec":{"exceptions":[{"policyName":"enforce-label","ruleNames":["enforce-label"]}],"match":{"any":[{"resources":{"kinds":["Pod"]}}]}}}`),
			},
			want: 1,
		},
		{
			name: "PolicyExceptions enabled. Defined namespace matches namespace passed",
			args: args{
				opts: ValidationOptions{
					Enabled:   true,
					Namespace: "kyverno",
				},
				resource: []byte(`{"apiVersion":"kyverno.io/v2","kind":"PolicyException","metadata":{"name":"enforce-label-exception","namespace":"kyverno"},"spec":{"exceptions":[{"policyName":"enforce-label","ruleNames":["enforce-label"]}],"match":{"any":[{"resources":{"kinds":["Pod"]}}]}}}`),
			},
			want: 0,
		},
		{
			name: "PolicyExceptions enabled. All namespaces are enabled",
			args: args{
				opts: ValidationOptions{
					Enabled:   true,
					Namespace: "*",
				},
				resource: []byte(`{"apiVersion":"kyverno.io/v2","kind":"PolicyException","metadata":{"name":"enforce-label-exception","namespace":"kyverno"},"spec":{"exceptions":[{"policyName":"enforce-label","ruleNames":["enforce-label"]}],"match":{"any":[{"resources":{"kinds":["Pod"]}}]}}}`),
			},
			want: 0,
		},
	}
	for _, c := range tc {
		t.Run(c.name, func(t *testing.T) {
			var meta metav1.PartialObjectMetadata
			err := json.Unmarshal(c.args.resource, &meta)
			assert.NilError(t, err)
			warnings := ValidateNamespace(context.Background(), logging.GlobalLogger(), meta.GetNamespace(), c.args.opts)
			assert.Assert(t, len(warnings) == c.want)
		})
	}
}

func Test_ValidateScopeReachNamespaces(t *testing.T) {
	polex := func(ns, kind string, namespaces ...string) *policiesv1beta1.PolicyException {
		return &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "polex", Namespace: ns},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "vpol-1", Kind: kind}},
				Namespaces: namespaces,
			},
		}
	}
	const nvpol = "NamespacedValidatingPolicy"
	all := ValidationOptions{Enabled: true, Namespace: "*"}
	testCases := []struct {
		name  string
		polex *policiesv1beta1.PolicyException
		opts  ValidationOptions
		want  []string
	}{{
		name:  "no namespaces is admitted",
		polex: polex("a", nvpol),
		opts:  all,
	}, {
		name:  "own namespace is admitted",
		polex: polex("a", nvpol, "a"),
		opts:  all,
	}, {
		name:  "foreign entry is rejected",
		polex: polex("a", nvpol, "b"),
		opts:  all,
		want: []string{
			`spec.namespaces[0]: Invalid value: "b": exceptionNamespace is "*": a namespaced policy only accepts exceptions from its own namespace, so this entry must equal the exception namespace "a"`,
		},
	}, {
		name:  "own plus foreign entry rejects only the foreign one",
		polex: polex("a", nvpol, "a", "b", "c"),
		opts:  all,
		want: []string{
			`spec.namespaces[1]: Invalid value: "b": exceptionNamespace is "*": a namespaced policy only accepts exceptions from its own namespace, so this entry must equal the exception namespace "a"`,
			`spec.namespaces[2]: Invalid value: "c": exceptionNamespace is "*": a namespaced policy only accepts exceptions from its own namespace, so this entry must equal the exception namespace "a"`,
		},
	}, {
		name:  "cluster-scoped ref is admitted",
		polex: polex("a", "ValidatingPolicy", "b"),
		opts:  all,
	}, {
		name: "mixed namespaced and cluster-scoped refs reject the foreign entry",
		polex: func() *policiesv1beta1.PolicyException {
			p := polex("a", nvpol, "a", "b")
			p.Spec.PolicyRefs = append(p.Spec.PolicyRefs, policiesv1beta1.PolicyRef{Name: "vpol-2", Kind: "ValidatingPolicy"})
			return p
		}(),
		opts: all,
		want: []string{
			`spec.namespaces[1]: Invalid value: "b": exceptionNamespace is "*": a namespaced policy only accepts exceptions from its own namespace, so this entry must equal the exception namespace "a"`,
		},
	}, {
		name:  "concrete namespace is unchanged",
		polex: polex("central", nvpol, "b"),
		opts:  ValidationOptions{Enabled: true, Namespace: "central"},
	}, {
		name:  "unset namespace is unchanged",
		polex: polex("a", nvpol, "b"),
		opts:  ValidationOptions{Enabled: true},
	}, {
		name:  "disabled is unchanged",
		polex: polex("a", nvpol, "b"),
		opts:  ValidationOptions{Enabled: false, Namespace: "*"},
	}}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, e := range ValidateScopeReachNamespaces(tc.polex, tc.opts) {
				got = append(got, e.Error())
			}
			assert.DeepEqual(t, tc.want, got)
		})
	}
}

func Test_ValidateCompensatingControls(t *testing.T) {
	validations := []admissionregistrationv1.Validation{{Expression: "true"}}
	testCases := []struct {
		name string
		spec policiesv1beta1.PolicyExceptionSpec
		want []string
	}{{
		name: "no validations means no warning",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "mpol-1", Kind: "MutatingPolicy"}},
		},
		want: nil,
	}, {
		name: "validations on a ValidatingPolicy are supported",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  []policiesv1beta1.PolicyRef{{Name: "vpol-1", Kind: "ValidatingPolicy"}},
			Validations: validations,
		},
		want: nil,
	}, {
		name: "validations on a NamespacedValidatingPolicy are supported",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  []policiesv1beta1.PolicyRef{{Name: "vpol-1", Kind: "NamespacedValidatingPolicy"}},
			Validations: validations,
		},
		want: nil,
	}, {
		name: "validations on a MutatingPolicy warn",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  []policiesv1beta1.PolicyRef{{Name: "mpol-1", Kind: "MutatingPolicy"}},
			Validations: validations,
		},
		want: []string{"spec.validations is only evaluated for ValidatingPolicy and NamespacedValidatingPolicy; it will be ignored for the referenced MutatingPolicy."},
	}, {
		name: "unsupported kinds are deduplicated and the supported one is omitted",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{
				{Name: "vpol-1", Kind: "ValidatingPolicy"},
				{Name: "gpol-1", Kind: "GeneratingPolicy"},
				{Name: "gpol-2", Kind: "GeneratingPolicy"},
				{Name: "dpol-1", Kind: "DeletingPolicy"},
			},
			Validations: validations,
		},
		want: []string{"spec.validations is only evaluated for ValidatingPolicy and NamespacedValidatingPolicy; it will be ignored for the referenced GeneratingPolicy, DeletingPolicy."},
	}}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ValidateCompensatingControls(&tc.spec)
			assert.DeepEqual(t, tc.want, got)
		})
	}
}

func Test_ValidateCompensatingControlExpressions(t *testing.T) {
	vpolRef := []policiesv1beta1.PolicyRef{{Name: "vpol-1", Kind: "ValidatingPolicy"}}
	testCases := []struct {
		name      string
		spec      policiesv1beta1.PolicyExceptionSpec
		wantErr   bool
		wantField string
	}{{
		name: "no validations",
		spec: policiesv1beta1.PolicyExceptionSpec{PolicyRefs: vpolRef},
	}, {
		name: "valid expression",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  vpolRef,
			Validations: []admissionregistrationv1.Validation{{Expression: "has(object.metadata.name)"}},
		},
	}, {
		name: "syntax error is rejected before the exception can break its policy",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  vpolRef,
			Validations: []admissionregistrationv1.Validation{{Expression: "object.metadata.name =="}},
		},
		wantErr:   true,
		wantField: "spec.validations[0].expression",
	}, {
		name: "non-boolean expression is rejected",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  vpolRef,
			Validations: []admissionregistrationv1.Validation{{Expression: "object.metadata.name"}},
		},
		wantErr:   true,
		wantField: "spec.validations[0].expression",
	}, {
		name: "bad messageExpression is rejected",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: vpolRef,
			Validations: []admissionregistrationv1.Validation{{
				Expression:        "true",
				MessageExpression: "1 + 1",
			}},
		},
		wantErr:   true,
		wantField: "spec.validations[0].messageExpression",
	}, {
		name: "policy-scoped identifiers are out of scope for an exception",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  vpolRef,
			Validations: []admissionregistrationv1.Validation{{Expression: "variables.env == 'prod'"}},
		},
		wantErr:   true,
		wantField: "spec.validations[0].expression",
	}, {
		// the ValidatingPolicy environment says nothing about what a MutatingPolicy accepts, and
		// the field is ignored there anyway, so it is only warned about, never rejected
		name: "kinds that ignore the field are not compiled",
		spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:  []policiesv1beta1.PolicyRef{{Name: "mpol-1", Kind: "MutatingPolicy"}},
			Validations: []admissionregistrationv1.Validation{{Expression: "object.metadata.name =="}},
		},
	}}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateCompensatingControlExpressions(&policiesv1beta1.PolicyException{Spec: tc.spec})
			if !tc.wantErr {
				assert.Equal(t, 0, len(errs))
				return
			}
			assert.Equal(t, 1, len(errs))
			assert.Equal(t, tc.wantField, errs[0].Field)
		})
	}
}

func Test_ValidateScopeReach(t *testing.T) {
	namespacedRef := []policiesv1beta1.PolicyRef{{Name: "require-team-label", Kind: "NamespacedValidatingPolicy"}}
	clusterRef := []policiesv1beta1.PolicyRef{{Name: "cluster-require-owner-label", Kind: "ValidatingPolicy"}}

	testCases := []struct {
		name string
		opts ValidationOptions
		refs []policiesv1beta1.PolicyRef
		want int
	}{
		{
			name: "disabled: no warning regardless of scope",
			opts: ValidationOptions{Enabled: false, Namespace: "*"},
			refs: namespacedRef,
			want: 0,
		},
		{
			name: "concrete scope: no warning, central namespace covers the exception",
			opts: ValidationOptions{Enabled: true, Namespace: "kyverno"},
			refs: namespacedRef,
			want: 0,
		},
		{
			name: "unset scope: no warning here, ValidateNamespace already covers it",
			opts: ValidationOptions{Enabled: true, Namespace: ""},
			refs: namespacedRef,
			want: 0,
		},
		{
			name: "all-namespaces scope targeting a namespaced policy: warns, no central namespace exists",
			opts: ValidationOptions{Enabled: true, Namespace: "*"},
			refs: namespacedRef,
			want: 1,
		},
		{
			name: "all-namespaces scope targeting a cluster-scoped policy: no warning, documented reach",
			opts: ValidationOptions{Enabled: true, Namespace: "*"},
			refs: clusterRef,
			want: 0,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			polex := &policiesv1beta1.PolicyException{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b"},
				Spec:       policiesv1beta1.PolicyExceptionSpec{PolicyRefs: tc.refs},
			}
			warnings := ValidateScopeReach(polex, tc.opts)
			assert.Equal(t, tc.want, len(warnings))
		})
	}
}
