package admissionpolicygenerator

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apimachineryyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/generic"
	"k8s.io/apiserver/pkg/admission/plugin/policy/matching"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

var (
	expectedBaselinePSSPolicies = []string{
		"disallow-capabilities",
		"disallow-host-namespaces",
		"disallow-host-path",
		"disallow-host-ports",
		"disallow-host-probes",
		"disallow-host-process",
		"disallow-privileged-containers",
		"disallow-proc-mount",
		"disallow-selinux",
		"restrict-apparmor-profiles",
		"restrict-seccomp",
		"restrict-sysctls",
	}
	expectedRestrictedOnlyPSSPolicies = []string{
		"disallow-capabilities-strict",
		"disallow-privilege-escalation",
		"disallow-proc-mount-strict",
		"require-run-as-non-root-user",
		"require-run-as-nonroot",
		"restrict-seccomp-strict",
		"restrict-volume-types",
	}
)

func findHelmBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("helm"); err == nil {
		return p
	}
	repoHelm := filepath.Clean(filepath.Join("..", "..", "..", ".tools", "helm"))
	if p, err := exec.LookPath(repoHelm); err == nil {
		return p
	}
	return ""
}

func renderPSSChartPolicies(t *testing.T, helmBin string, extraArgs ...string) []*policiesv1beta1.ValidatingPolicy {
	t.Helper()
	chartDir := filepath.Clean(filepath.Join("..", "..", "..", "charts", "kyverno-policies"))
	args := append([]string{"template", "kyverno-policies", chartDir, "--kube-version", "v1.37.0"}, extraArgs...)
	cmd := exec.Command(helmBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "helm template failed: %s", stderr.String())

	var policies []*policiesv1beta1.ValidatingPolicy
	dec := apimachineryyaml.NewYAMLOrJSONDecoder(&stdout, 4096)
	for {
		var raw unstructured.Unstructured
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if len(raw.Object) == 0 || raw.GetKind() != "ValidatingPolicy" {
			continue
		}
		var vp policiesv1beta1.ValidatingPolicy
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(raw.Object, &vp))
		policies = append(policies, &vp)
	}
	return policies
}

// compileNativeKubernetesVAP compiles every CEL expression on a generated ValidatingAdmissionPolicy
// using Kubernetes' upstream BaseEnvSet without Kyverno-specific CEL extensions.
func compileNativeKubernetesVAP(t *testing.T, vap *admissionregistrationv1.ValidatingAdmissionPolicy) (validating.Validator, generic.PolicyMatcher) {
	t.Helper()
	compiler, err := cel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	require.NoError(t, err)

	hasParam := vap.Spec.ParamKind != nil
	optionalVars := cel.OptionalVariableDeclarations{HasParams: hasParam, HasAuthorizer: false}

	for _, v := range vap.Spec.Variables {
		res := compiler.CompileAndStoreVariable(&validating.Variable{Name: v.Name, Expression: v.Expression}, optionalVars, environment.StoredExpressions)
		if res.Error != nil {
			require.NoError(t, res.Error, "VAP %s variable %q failed native Kubernetes CEL compilation", vap.Name, v.Name)
		}
	}

	mcAccessors := make([]cel.ExpressionAccessor, len(vap.Spec.MatchConditions))
	for i, mc := range vap.Spec.MatchConditions {
		mcAccessors[i] = &matchconditions.MatchCondition{Name: mc.Name, Expression: mc.Expression}
	}
	mcEval := compiler.CompileCondition(mcAccessors, optionalVars, environment.NewExpressions)
	require.Empty(t, mcEval.CompilationErrors(), "VAP %s matchConditions failed native Kubernetes CEL compilation", vap.Name)

	valAccessors := make([]cel.ExpressionAccessor, len(vap.Spec.Validations))
	msgAccessors := make([]cel.ExpressionAccessor, len(vap.Spec.Validations))
	for i, v := range vap.Spec.Validations {
		valAccessors[i] = &validating.ValidationCondition{
			Expression: v.Expression,
			Message:    v.Message,
			Reason:     v.Reason,
		}
		if v.MessageExpression != "" {
			msgAccessors[i] = &validating.MessageExpressionCondition{
				MessageExpression: v.MessageExpression,
			}
		}
	}
	valEval := compiler.CompileCondition(valAccessors, optionalVars, environment.StoredExpressions)
	require.Empty(t, valEval.CompilationErrors(), "VAP %s validations failed native Kubernetes CEL compilation", vap.Name)
	msgEval := compiler.CompileCondition(msgAccessors, optionalVars, environment.StoredExpressions)
	require.Empty(t, msgEval.CompilationErrors(), "VAP %s messageExpressions failed native Kubernetes CEL compilation", vap.Name)

	aaAccessors := make([]cel.ExpressionAccessor, len(vap.Spec.AuditAnnotations))
	for i, aa := range vap.Spec.AuditAnnotations {
		aaAccessors[i] = &validating.AuditAnnotationCondition{
			Key:             aa.Key,
			ValueExpression: aa.ValueExpression,
		}
	}
	aaEval := compiler.CompileCondition(aaAccessors, optionalVars, environment.StoredExpressions)
	require.Empty(t, aaEval.CompilationErrors(), "VAP %s auditAnnotations failed native Kubernetes CEL compilation", vap.Name)

	var matchPolicy admissionregistrationv1.MatchPolicyType
	if vap.Spec.MatchConstraints == nil || vap.Spec.MatchConstraints.MatchPolicy == nil {
		matchPolicy = admissionregistrationv1.Equivalent
	} else {
		matchPolicy = *vap.Spec.MatchConstraints.MatchPolicy
	}

	mcMatcher := matchconditions.NewMatcher(mcEval, vap.Spec.FailurePolicy, "", string(matchPolicy), "")
	validator := validating.NewValidator(valEval, mcMatcher, aaEval, msgEval, vap.Spec.FailurePolicy, nil)

	nsIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, nsIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}))
	require.NoError(t, nsIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}))
	nsLister := corev1listers.NewNamespaceLister(nsIndexer)
	matcher := generic.NewPolicyMatcher(matching.NewMatcher(nsLister, kubefake.NewSimpleClientset()))

	return validator, matcher
}

func evaluateNativeVAP(
	t *testing.T,
	vap *admissionregistrationv1.ValidatingAdmissionPolicy,
	binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	validator validating.Validator,
	matcher generic.PolicyMatcher,
	pod *corev1.Pod,
	subresource string,
	op admission.Operation,
	userInfo *authenticationv1.UserInfo,
) (matched bool, denied bool) {
	t.Helper()
	vapCopy := vap.DeepCopy()
	if vapCopy.Spec.MatchConstraints != nil {
		if vapCopy.Spec.MatchConstraints.NamespaceSelector == nil {
			vapCopy.Spec.MatchConstraints.NamespaceSelector = &metav1.LabelSelector{}
		}
		if vapCopy.Spec.MatchConstraints.ObjectSelector == nil {
			vapCopy.Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{}
		}
	}
	bindingCopy := binding.DeepCopy()
	if bindingCopy.Spec.MatchResources == nil {
		bindingCopy.Spec.MatchResources = &admissionregistrationv1.MatchResources{}
	}
	if bindingCopy.Spec.MatchResources.NamespaceSelector == nil {
		bindingCopy.Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{}
	}
	if bindingCopy.Spec.MatchResources.ObjectSelector == nil {
		bindingCopy.Spec.MatchResources.ObjectSelector = &metav1.LabelSelector{}
	}

	podObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: podObj}
	u.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))

	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	attrs := admission.NewAttributesRecord(u, nil, gvk, pod.Namespace, pod.Name, gvr, subresource, op, nil, false, admissionpolicy.ResolveUser(userInfo))
	o := admission.NewObjectInterfacesFromScheme(runtime.NewScheme())

	defMatch, _, _, err := matcher.DefinitionMatches(attrs, o, validating.NewValidatingAdmissionPolicyAccessor(vapCopy))
	require.NoError(t, err)
	if !defMatch {
		return false, false
	}
	bindMatch, err := matcher.BindingMatches(attrs, o, validating.NewValidatingAdmissionPolicyBindingAccessor(bindingCopy))
	require.NoError(t, err)
	if !bindMatch {
		return false, false
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pod.Namespace}}
	versionedAttr, err := admission.NewVersionedAttributes(attrs, gvk, nil)
	require.NoError(t, err)
	res := validator.Validate(context.Background(), gvr, versionedAttr, nil, ns, celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) == 0 {
		return false, false
	}
	for _, d := range res.Decisions {
		require.NotEqual(t, validating.EvalError, d.Evaluation, "VAP %s evaluation error: %s", vap.Name, d.Message)
		if d.Action == validating.ActionDeny {
			return true, true
		}
	}
	return true, false
}

func compliantRestrictedPod(namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "compliant-pod", Namespace: namespace},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true),
				RunAsUser:    ptr.To[int64](1000),
				RunAsGroup:   ptr.To[int64](1000),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "nginx:1.27",
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{"ALL"},
					},
				},
			}},
		},
	}
}

func pssViolatingPods() map[string]*corev1.Pod {
	base := func(mutate func(*corev1.Pod)) *corev1.Pod {
		p := compliantRestrictedPod("default")
		mutate(p)
		return p
	}
	return map[string]*corev1.Pod{
		"disallow-capabilities": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Capabilities.Add = []corev1.Capability{"NET_ADMIN"}
		}),
		"disallow-host-namespaces": base(func(p *corev1.Pod) {
			p.Spec.HostNetwork = true
		}),
		"disallow-host-path": base(func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{
				Name:         "host",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/log"}},
			}}
		}),
		"disallow-host-ports": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
		}),
		"disallow-host-probes": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].LivenessProbe = &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Host: "127.0.0.1", Path: "/healthz"},
				},
			}
		}),
		"disallow-host-process": base(func(p *corev1.Pod) {
			p.Spec.SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: ptr.To(true)}
		}),
		"disallow-privileged-containers": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Privileged = ptr.To(true)
		}),
		"disallow-proc-mount": base(func(p *corev1.Pod) {
			pm := corev1.UnmaskedProcMount
			p.Spec.Containers[0].SecurityContext.ProcMount = &pm
		}),
		"disallow-selinux": base(func(p *corev1.Pod) {
			p.Spec.SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{Type: "spc_t"}
		}),
		"restrict-apparmor-profiles": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.AppArmorProfile = &corev1.AppArmorProfile{
				Type: corev1.AppArmorProfileTypeUnconfined,
			}
		}),
		"restrict-seccomp": base(func(p *corev1.Pod) {
			p.Spec.SecurityContext.SeccompProfile = &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeUnconfined,
			}
		}),
		"restrict-sysctls": base(func(p *corev1.Pod) {
			p.Spec.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "kernel.msgmax", Value: "65536"}}
		}),
		"disallow-capabilities-strict": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Capabilities.Drop = nil
		}),
		"disallow-privilege-escalation": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = ptr.To(true)
		}),
		"disallow-proc-mount-strict": base(func(p *corev1.Pod) {
			pm := corev1.UnmaskedProcMount
			p.Spec.HostUsers = ptr.To(false)
			p.Spec.Containers[0].SecurityContext.ProcMount = &pm
		}),
		"require-run-as-non-root-user": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.RunAsUser = ptr.To[int64](0)
		}),
		"require-run-as-nonroot": base(func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsNonRoot = ptr.To(false)
		}),
		"restrict-seccomp-strict": base(func(p *corev1.Pod) {
			p.Spec.SecurityContext.SeccompProfile = nil
		}),
		"restrict-volume-types": base(func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{
				Name:         "nfs",
				VolumeSource: corev1.VolumeSource{NFS: &corev1.NFSVolumeSource{Server: "10.0.0.1", Path: "/export"}},
			}}
		}),
		"require-non-root-groups": base(func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.RunAsGroup = ptr.To[int64](0)
		}),
	}
}

func TestPSSChart_NativeVAPGenerationAndEvaluation(t *testing.T) {
	t.Parallel()
	helmBin := findHelmBinary(t)
	if helmBin == "" {
		t.Skip("helm binary not found in PATH or .tools/helm")
	}

	t.Run("default values keep pod-controller autogen and skip VAP generation", func(t *testing.T) {
		t.Parallel()
		policies := renderPSSChartPolicies(t, helmBin)
		assert.Len(t, policies, len(expectedBaselinePSSPolicies))
		for _, vp := range policies {
			c, kubeClient, kyvernoClient := newVAPTestController(t, vp)
			require.NoError(t, c.handleVAPGeneration(context.Background(), engineapi.NewValidatingPolicy(vp)))
			_, vapErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), "vpol-"+vp.Name, metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(vapErr), "default chart values should not generate VAP for %s", vp.Name)
			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(context.Background(), vp.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
		}
	})

	t.Run("full baseline and restricted PSS set generates valid native VAPs and bindings", func(t *testing.T) {
		t.Parallel()
		policies := renderPSSChartPolicies(
			t,
			helmBin,
			"--set", "podSecurityStandard=restricted",
			"--set", "includeOtherPolicies={require-non-root-groups}",
			"--set", "includeRestrictedPolicies={require-run-as-non-root-user}",
			"--set", "podSecurityUserNamespaces=true",
			"--set", "podSecurityVersion=v1.37",
			"--set", "validationFailureAction=Enforce",
			"--set", "validatingAdmissionPolicy=true",
			"--set", "vpolExclude.excludeNamespaces={kube-system}",
			"--set", "vpolExclude.excludeSubjects[0].kind=ServiceAccount",
			"--set", "vpolExclude.excludeSubjects[0].namespace=kube-system",
			"--set", "vpolExclude.excludeSubjects[0].name=default",
			"--set", "vpolExclude.excludeSubjects[1].kind=Group",
			"--set", "vpolExclude.excludeSubjects[1].name=system:masters",
			"--set-string", "auditAnnotations.evaluated-by='kyverno-pss'",
		)

		expectedNames := make([]string, 0, len(expectedBaselinePSSPolicies)+len(expectedRestrictedOnlyPSSPolicies)+1)
		expectedNames = append(expectedNames, expectedBaselinePSSPolicies...)
		expectedNames = append(expectedNames, expectedRestrictedOnlyPSSPolicies...)
		expectedNames = append(expectedNames, "require-non-root-groups")

		gotNames := make([]string, 0, len(policies))
		for _, vp := range policies {
			gotNames = append(gotNames, vp.Name)
		}
		assert.ElementsMatch(t, expectedNames, gotNames)

		violatingPods := pssViolatingPods()
		compliant := compliantRestrictedPod("default")
		excludedSA := &authenticationv1.UserInfo{Username: "system:serviceaccount:kube-system:default"}
		regularUser := &authenticationv1.UserInfo{Username: "dev-user", Groups: []string{"system:authenticated"}}

		for _, vp := range policies {
			t.Run(vp.Name, func(t *testing.T) {
				ctx := context.Background()
				c, kubeClient, kyvernoClient := newVAPTestController(t, vp)
				require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vp)))

				vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+vp.Name, metav1.GetOptions{})
				require.NoError(t, err)
				binding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, "vpol-"+vp.Name+"-binding", metav1.GetOptions{})
				require.NoError(t, err)
				updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vp.Name, metav1.GetOptions{})
				require.NoError(t, err)
				assert.True(t, updated.Status.Generated)

				assert.Equal(t, "vpol-"+vp.Name, binding.Spec.PolicyName)
				assert.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
				require.NotNil(t, vap.Spec.FailurePolicy)
				assert.Equal(t, admissionregistrationv1.Fail, *vap.Spec.FailurePolicy)
				require.NotNil(t, vap.Spec.MatchConstraints)
				require.Len(t, vap.Spec.MatchConstraints.ResourceRules, 1)
				assert.Equal(t, []string{"pods", "pods/ephemeralcontainers"}, vap.Spec.MatchConstraints.ResourceRules[0].Resources)

				for _, mc := range vap.Spec.MatchConditions {
					assert.NotContains(t, mc.Expression, "parseServiceAccount", "native VAP CEL must not use Kyverno-only parseServiceAccount")
				}

				validator, matcher := compileNativeKubernetesVAP(t, vap)

				// Compliant pod must be allowed.
				matched, denied := evaluateNativeVAP(t, vap, binding, validator, matcher, compliant, "", admission.Create, regularUser)
				assert.True(t, matched)
				assert.False(t, denied, "compliant pod should pass %s", vp.Name)

				// Policy-specific violating pod must be denied.
				badPod, ok := violatingPods[vp.Name]
				require.True(t, ok, "missing violating pod case for %s", vp.Name)
				matched, denied = evaluateNativeVAP(t, vap, binding, validator, matcher, badPod, "", admission.Create, regularUser)
				assert.True(t, matched)
				assert.True(t, denied, "violating pod should be denied by %s", vp.Name)

				// Excluded ServiceAccount and excluded namespace must skip evaluation.
				matched, denied = evaluateNativeVAP(t, vap, binding, validator, matcher, badPod, "", admission.Create, excludedSA)
				assert.False(t, matched, "excluded ServiceAccount should skip %s", vp.Name)
				assert.False(t, denied)

				nsPod := badPod.DeepCopy()
				nsPod.Namespace = "kube-system"
				matched, denied = evaluateNativeVAP(t, vap, binding, validator, matcher, nsPod, "", admission.Create, regularUser)
				assert.False(t, matched, "excluded namespace should skip %s", vp.Name)
				assert.False(t, denied)
			})
		}

		// Ephemeral container UPDATE path must match pods/ephemeralcontainers and deny violations.
		ephemPod := compliantRestrictedPod("default")
		ephemPod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name:  "debug",
				Image: "busybox",
				SecurityContext: &corev1.SecurityContext{
					Privileged: ptr.To(true),
				},
			},
		}}
		for _, vp := range policies {
			if vp.Name != "disallow-privileged-containers" {
				continue
			}
			c, kubeClient, _ := newVAPTestController(t, vp)
			require.NoError(t, c.handleVAPGeneration(context.Background(), engineapi.NewValidatingPolicy(vp)))
			vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), "vpol-"+vp.Name, metav1.GetOptions{})
			require.NoError(t, err)
			binding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.Background(), "vpol-"+vp.Name+"-binding", metav1.GetOptions{})
			require.NoError(t, err)
			validator, matcher := compileNativeKubernetesVAP(t, vap)
			matched, denied := evaluateNativeVAP(t, vap, binding, validator, matcher, ephemPod, "ephemeralcontainers", admission.Update, regularUser)
			assert.True(t, matched, "pods/ephemeralcontainers UPDATE should match %s", vp.Name)
			assert.True(t, denied, "privileged ephemeralContainer should be denied by %s", vp.Name)
		}
	})

	t.Run("per-policy opt-out keeps specific policy on Kyverno evaluation and cleans up stale VAP", func(t *testing.T) {
		t.Parallel()
		policies := renderPSSChartPolicies(
			t,
			helmBin,
			"--set", "podSecurityStandard=custom",
			"--set", "podSecurityPolicies={disallow-privileged-containers}",
			"--set", "validatingAdmissionPolicy=true",
			"--set", "validatingAdmissionPolicyByPolicy.disallow-privileged-containers=false",
		)
		require.Len(t, policies, 1)
		vp := policies[0]
		existing := []runtime.Object{
			&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + vp.Name}},
			&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + vp.Name + "-binding"}},
		}
		vp.Status.Generated = true
		c, kubeClient, kyvernoClient := newVAPTestController(t, vp, existing...)
		require.NoError(t, c.handleVAPGeneration(context.Background(), engineapi.NewValidatingPolicy(vp)))

		_, vapErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), "vpol-"+vp.Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(vapErr))
		_, bindErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.Background(), "vpol-"+vp.Name+"-binding", metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(bindErr))
		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(context.Background(), vp.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.Generated)
		assert.Contains(t, updated.Status.GetConditionStatus().Message, "not enabled")
	})
}

// TestPSSNativeVAP_WithoutHelm verifies native VAP generation, upstream Kubernetes CEL compilation,
// and admission enforcement (including ServiceAccount exclusion and ephemeral containers) without
// requiring the helm binary in PATH.
func TestPSSNativeVAP_WithoutHelm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	vp := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "disallow-privileged-containers"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Enabled: ptr.To(false),
				},
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{
					Enabled: ptr.To(true),
				},
			},
			FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
			ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods", "pods/ephemeralcontainers"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "exclude-subjects",
				Expression: "!(request.userInfo.username == 'system:serviceaccount:kube-system:default')",
			}},
			Validations: []admissionregistrationv1.Validation{{
				Expression: `(!has(object.spec.containers) || object.spec.containers.all(c, !has(c.securityContext) || !has(c.securityContext.privileged) || c.securityContext.privileged == false)) && (!has(object.spec.initContainers) || object.spec.initContainers.all(c, !has(c.securityContext) || !has(c.securityContext.privileged) || c.securityContext.privileged == false)) && (!has(object.spec.ephemeralContainers) || object.spec.ephemeralContainers.all(c, !has(c.securityContext) || !has(c.securityContext.privileged) || c.securityContext.privileged == false))`,
				Message:    "Privileged mode is disallowed.",
			}},
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vp)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vp)))

	vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+vp.Name, metav1.GetOptions{})
	require.NoError(t, err)
	binding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, "vpol-"+vp.Name+"-binding", metav1.GetOptions{})
	require.NoError(t, err)
	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vp.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updated.Status.Generated)

	validator, matcher := compileNativeKubernetesVAP(t, vap)
	regularUser := &authenticationv1.UserInfo{Username: "dev-user"}
	excludedSA := &authenticationv1.UserInfo{Username: "system:serviceaccount:kube-system:default"}

	badPod := pssViolatingPods()["disallow-privileged-containers"]
	matched, denied := evaluateNativeVAP(t, vap, binding, validator, matcher, badPod, "", admission.Create, regularUser)
	assert.True(t, matched)
	assert.True(t, denied)

	matched, denied = evaluateNativeVAP(t, vap, binding, validator, matcher, badPod, "", admission.Create, excludedSA)
	assert.False(t, matched)
	assert.False(t, denied)
}
