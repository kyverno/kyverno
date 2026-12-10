package admissionpolicygenerator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const (
	fanoutUID  = types.UID("policy-uid")
	fanoutName = "disallow-privilege-escalation"
)

// fanoutVpol is the autogen test policy with an owner-reference-ready identity. Nil controllers
// selects every built-in controller.
func fanoutVpol(controllers []string) *policiesv1beta1.ValidatingPolicy {
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.TypeMeta = metav1.TypeMeta{APIVersion: "policies.kyverno.io/v1beta1", Kind: "ValidatingPolicy"}
	vpol.UID = fanoutUID
	vpol.Spec.AutogenConfiguration.PodControllers.Controllers = controllers
	return vpol
}

// cachedAs returns a copy of vpol as the informer would hold it after a successful generation.
func cachedAs(vpol *policiesv1beta1.ValidatingPolicy, generated bool) *policiesv1beta1.ValidatingPolicy {
	out := vpol.DeepCopy()
	out.Status.Generated = generated
	return out
}

func generate(c *controller, vpol *policiesv1beta1.ValidatingPolicy) error {
	return c.handleVAPGeneration(context.Background(), engineapi.NewValidatingPolicy(vpol))
}

// refreshListers rebuilds the VAP and binding listers from what the fake client holds, as the
// informers would after the events of a reconcile were delivered.
func refreshListers(t *testing.T, c *controller, kube *kubefake.Clientset) {
	t.Helper()
	vaps, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	bindings, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for i := range vaps.Items {
		require.NoError(t, vapIndexer.Add(&vaps.Items[i]))
	}
	for i := range bindings.Items {
		require.NoError(t, bindingIndexer.Add(&bindings.Items[i]))
	}
	c.vapLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer)
	c.vapbindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer)
}

func vapNames(t *testing.T, kube *kubefake.Clientset) []string {
	t.Helper()
	list, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var out []string
	for _, item := range list.Items {
		out = append(out, item.Name)
	}
	slices.Sort(out)
	return out
}

func bindingNames(t *testing.T, kube *kubefake.Clientset) []string {
	t.Helper()
	list, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var out []string
	for _, item := range list.Items {
		out = append(out, item.Name)
	}
	slices.Sort(out)
	return out
}

func policyStatus(t *testing.T, c *controller, name string) policiesv1beta1.ValidatingPolicyStatus {
	t.Helper()
	got, err := c.kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return got.Status
}

// generatedController runs one generation and feeds the result back to the listers, so the next
// reconcile starts from a fully generated set like a running controller would.
func generatedController(t *testing.T, vpol *policiesv1beta1.ValidatingPolicy) (*controller, *kubefake.Clientset, *versionedfake.Clientset) {
	t.Helper()
	c, kube, kyverno := newVAPTestController(t, vpol)
	require.NoError(t, generate(c, vpol))
	refreshListers(t, c, kube)
	return c, kube, kyverno
}

func allVAPNames() []string {
	return []string{"vpol-" + fanoutName, "vpol-" + fanoutName + "-cronjobs", "vpol-" + fanoutName + "-defaults"}
}

func allBindingNames() []string {
	var out []string
	for _, name := range allVAPNames() {
		out = append(out, name+"-binding")
	}
	return out
}

func podExceptionFor(vpol *policiesv1beta1.ValidatingPolicy, name string, expressions ...string) *policiesv1beta1.PolicyException {
	var conditions []admissionregistrationv1.MatchCondition
	for i, expr := range expressions {
		conditions = append(conditions, admissionregistrationv1.MatchCondition{Name: fmt.Sprintf("%s-%d", name, i), Expression: expr})
	}
	return &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:      []policiesv1beta1.PolicyRef{{Name: vpol.Name, Kind: "ValidatingPolicy"}},
			MatchConditions: conditions,
		},
	}
}

func withExceptions(c *controller, exceptions ...*policiesv1beta1.PolicyException) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, ex := range exceptions {
		_ = indexer.Add(ex)
	}
	c.celpolexLister = policiesv1beta1listers.NewPolicyExceptionLister(indexer)
	c.polexEnabled, c.exceptionNamespace = true, "*"
}

// TestHandleVAPGeneration_PodControllerAutogen checks that a policy with pod-controller autogen
// generates the base ValidatingAdmissionPolicy and one per autogen group, including right after the
// policy is created, before the policystatus controller has written status.autogen.
func TestHandleVAPGeneration_PodControllerAutogen(t *testing.T) {
	tests := []struct {
		name           string
		statusConfigs  map[string]policiesv1beta1.ValidatingPolicyAutogen
		disableAutogen bool
		wantVAPs       []string
	}{{
		name:     "autogen in the spec, status.autogen not written yet",
		wantVAPs: allVAPNames(),
	}, {
		name:          "autogen in the spec and in status.autogen",
		statusConfigs: map[string]policiesv1beta1.ValidatingPolicyAutogen{"deployments": {}},
		wantVAPs:      allVAPNames(),
	}, {
		// autogen is on by default for pod-shaped policies, so an empty controllers list turns it off
		name:           "autogen turned off",
		disableAutogen: true,
		wantVAPs:       []string{"vpol-" + fanoutName},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := fanoutVpol([]string{"deployments", "cronjobs"})
			vpol.Status.Autogen.Configs = tt.statusConfigs
			if tt.disableAutogen {
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
			}
			c, kubeClient, _ := newVAPTestController(t, vpol)

			require.NoError(t, generate(c, vpol))

			assert.Equal(t, tt.wantVAPs, vapNames(t, kubeClient))
			var wantBindings []string
			for _, name := range tt.wantVAPs {
				wantBindings = append(wantBindings, name+"-binding")
			}
			assert.Equal(t, wantBindings, bindingNames(t, kubeClient))
			bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			for _, binding := range bindings.Items {
				assert.Equal(t, strings.TrimSuffix(binding.Name, "-binding"), binding.Spec.PolicyName, "the binding must point at its own policy")
				require.Len(t, binding.OwnerReferences, 1)
				assert.Equal(t, fanoutUID, binding.OwnerReferences[0].UID)
			}
			vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			for _, vap := range vaps.Items {
				require.Len(t, vap.OwnerReferences, 1, "a single owner reference keeps vap.go enqueueing the policy")
				assert.Equal(t, "ValidatingPolicy", vap.OwnerReferences[0].Kind)
			}
			status := policyStatus(t, c, fanoutName)
			assert.True(t, status.Generated)
			assert.Empty(t, status.GetConditionStatus().Message, "an empty message documents success")
		})
	}
}

// TestHandleVAPGeneration_VariantsMatchEngine checks that each generated variant carries exactly the
// rewritten spec the engine evaluates, and differs from the pod-shaped base.
func TestHandleVAPGeneration_VariantsMatchEngine(t *testing.T) {
	ctx := context.Background()
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	// every rewritten field reads object.spec or object.metadata
	vpol.Spec.MatchConditions = append(vpol.Spec.MatchConditions, admissionregistrationv1.MatchCondition{
		Name: "not-host-network", Expression: "!has(object.spec.hostNetwork) || !object.spec.hostNetwork",
	})
	vpol.Spec.Variables = []admissionregistrationv1.Variable{{Name: "containers", Expression: "object.spec.containers"}}
	vpol.Spec.AuditAnnotations = []admissionregistrationv1.AuditAnnotation{{Key: "workload", ValueExpression: "string(object.metadata.labels)"}}
	vpol.Spec.Validations = append(vpol.Spec.Validations, admissionregistrationv1.Validation{
		Expression:        "variables.containers.size() > 0",
		MessageExpression: "'found ' + string(object.spec.containers.size()) + ' containers'",
	})
	snapshot := vpol.DeepCopy()
	c, kubeClient, _ := newVAPTestController(t, vpol)
	require.NoError(t, generate(c, vpol))

	groups, err := vpolautogen.Autogen(vpol)
	require.NoError(t, err)
	require.Len(t, groups, 2)
	base, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+fanoutName, metav1.GetOptions{})
	require.NoError(t, err)
	for group, want := range groups {
		vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+fanoutName+"-"+group, metav1.GetOptions{})
		require.NoError(t, err, group)
		assert.Equal(t, want.Spec.Validations, vap.Spec.Validations, group)
		assert.Equal(t, want.Spec.MatchConditions, vap.Spec.MatchConditions, group)
		assert.Equal(t, want.Spec.Variables, vap.Spec.Variables, group)
		assert.Equal(t, want.Spec.AuditAnnotations, vap.Spec.AuditAnnotations, group)
		assert.NotEqual(t, base.Spec.Variables, vap.Spec.Variables, "%s variables must be rewritten", group)
		assert.NotEqual(t, base.Spec.AuditAnnotations, vap.Spec.AuditAnnotations, "%s audit annotations must be rewritten", group)
		assert.Equal(t, want.Spec.MatchConstraints, vap.Spec.MatchConstraints, group)
		assert.NotEqual(t, base.Spec.Validations, vap.Spec.Validations, "%s must not be built from the pod spec", group)
		assert.NotEqual(t, base.Spec.MatchConstraints, vap.Spec.MatchConstraints, group)
	}
	assert.Equal(t, snapshot, vpol, "reconciliation must not mutate the informer-cached policy")
}

// TestHandleVAPGeneration_DefaultControllers checks the targets of the generated variants when the
// policy doesn't narrow the controller list.
func TestHandleVAPGeneration_DefaultControllers(t *testing.T) {
	ctx := context.Background()
	vpol := fanoutVpol(nil)
	c, kubeClient, _ := newVAPTestController(t, vpol)
	require.NoError(t, generate(c, vpol))

	assert.Equal(t, allVAPNames(), vapNames(t, kubeClient))
	targets := func(name string) []string {
		vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		var out []string
		for _, rule := range vap.Spec.MatchConstraints.ResourceRules {
			for _, resource := range rule.Resources {
				out = append(out, rule.APIGroups[0]+"/"+rule.APIVersions[0]+"/"+resource)
			}
		}
		slices.Sort(out)
		return out
	}
	assert.Equal(t, []string{"apps/v1/daemonsets", "apps/v1/deployments", "apps/v1/replicasets", "apps/v1/statefulsets", "batch/v1/jobs"}, targets("vpol-"+fanoutName+"-defaults"))
	assert.Equal(t, []string{"batch/v1/cronjobs"}, targets("vpol-"+fanoutName+"-cronjobs"))
}

// TestHandleVAPGeneration_UntranslatableGeneratesNothing checks that when any member of the set
// cannot be expressed as a native policy, nothing is kept, including the base, and the reason is
// reported.
func TestHandleVAPGeneration_UntranslatableGeneratesNothing(t *testing.T) {
	// oversizedException returns a match condition that fits the limit for the base policy and
	// exceeds it once the autogen rewrite lengthens object.spec reads.
	oversizedException := func(t *testing.T, vpol *policiesv1beta1.ValidatingPolicy) *policiesv1beta1.PolicyException {
		t.Helper()
		for n := 1000; n < 20000; n += 25 {
			ex := podExceptionFor(vpol, "big", strings.Repeat("has(object.spec.a) || ", n)+"true")
			if ok, _ := admissionpolicy.CanGenerateNativePolicy([]policiesv1beta1.PolicyException{*ex}); !ok {
				break
			}
			rewritten, err := autogen.RewriteExceptions([]*policiesv1beta1.PolicyException{ex}, autogen.AutogenCronjobs)
			require.NoError(t, err)
			if ok, _ := admissionpolicy.CanGenerateNativePolicy([]policiesv1beta1.PolicyException{*rewritten[0]}); !ok {
				return ex
			}
		}
		t.Fatal("no exception size found that fits for the base policy but not for a variant")
		return nil
	}
	tests := []struct {
		name    string
		mutate  func(t *testing.T, c *controller, vpol *policiesv1beta1.ValidatingPolicy)
		wantMsg []string
	}{{
		name: "custom controller",
		mutate: func(_ *testing.T, _ *controller, vpol *policiesv1beta1.ValidatingPolicy) {
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments", "jobsets.v1alpha2.jobset.x-k8s.io"}
		},
		wantMsg: []string{"jobsets.v1alpha2.jobset.x-k8s.io", "not built-in controller names"},
	}, {
		name: "explicit form of a built-in controller",
		mutate: func(_ *testing.T, _ *controller, vpol *policiesv1beta1.ValidatingPolicy) {
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments.v1.apps"}
		},
		wantMsg: []string{"deployments.v1.apps", "not built-in controller names"},
	}, {
		name: "name that resolves to nothing lists the accepted names",
		mutate: func(_ *testing.T, _ *controller, vpol *policiesv1beta1.ValidatingPolicy) {
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"Deployment"}
		},
		wantMsg: []string{"Deployment", "not built-in controller names", strings.Join(autogen.ControllerNames(), ", ")},
	}, {
		name: "aliased object",
		mutate: func(_ *testing.T, _ *controller, vpol *policiesv1beta1.ValidatingPolicy) {
			vpol.Spec.Validations[0].Expression = "cel.bind(o, object, o.spec.containers.all(c, true))"
		},
		wantMsg: []string{"alias", "pod-template extraction"},
	}, {
		name: "exception with compensating controls",
		mutate: func(_ *testing.T, c *controller, vpol *policiesv1beta1.ValidatingPolicy) {
			ex := podExceptionFor(vpol, "controls")
			ex.Spec.Validations = []admissionregistrationv1.Validation{{Expression: "true"}}
			withExceptions(c, ex)
		},
		wantMsg: []string{"default/controls", "compensating controls"},
	}, {
		name: "exception that only exceeds the size limit after the rewrite",
		mutate: func(t *testing.T, c *controller, vpol *policiesv1beta1.ValidatingPolicy) {
			withExceptions(c, oversizedException(t, vpol))
		},
		wantMsg: []string{`autogen group "`, "code point limit"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vpol := fanoutVpol([]string{"deployments", "cronjobs"})
			c, kubeClient, _ := generatedController(t, vpol)
			require.Equal(t, allVAPNames(), vapNames(t, kubeClient), "the test starts from a fully generated set")

			changed := cachedAs(vpol, true)
			tt.mutate(t, c, changed)
			require.NoError(t, generate(c, changed))

			assert.Empty(t, vapNames(t, kubeClient), "every generated policy must be removed")
			assert.Empty(t, bindingNames(t, kubeClient), "every generated binding must be removed")
			status := policyStatus(t, c, fanoutName)
			assert.False(t, status.Generated)
			assert.True(t, strings.HasPrefix(status.GetConditionStatus().Message, "skip generating ValidatingAdmissionPolicy: "), status.GetConditionStatus().Message)
			for _, want := range tt.wantMsg {
				assert.Contains(t, status.GetConditionStatus().Message, want)
			}
		})
	}
}

// TestHandleVAPGeneration_ExceptionsRewrittenPerVariant checks that each variant gets exceptions
// rewritten for its own object layout, and that the expiry requeue is armed on every path, also
// when generation is skipped.
func TestHandleVAPGeneration_ExceptionsRewrittenPerVariant(t *testing.T) {
	ctx := context.Background()
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, _ := newVAPTestController(t, vpol)
	ex := podExceptionFor(vpol, "host-network", "object.spec.hostNetwork == true")
	deadline := time.Now().Add(time.Hour)
	ex.Spec.ExpiresAt = &metav1.Time{Time: deadline}
	withExceptions(c, ex)
	queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
	c.queue = queue
	key := "ValidatingPolicy/" + vpol.Name

	require.NoError(t, generate(c, vpol))

	assert.Contains(t, queue.delays, key, "expiry must be armed for a policy that fans out")
	for name, want := range map[string]string{
		"vpol-" + fanoutName:               "object.spec.hostNetwork",
		"vpol-" + fanoutName + "-defaults": "object.spec.template.spec.hostNetwork",
		"vpol-" + fanoutName + "-cronjobs": "object.spec.jobTemplate.spec.template.spec.hostNetwork",
	} {
		vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err, name)
		var found bool
		for _, mc := range vap.Spec.MatchConditions {
			found = found || strings.Contains(mc.Expression, want)
		}
		assert.True(t, found, "%s must carry the exception condition %q, got %v", name, want, vap.Spec.MatchConditions)
	}

	// a gate that skips generation still arms the timer
	clear(queue.delays)
	skipped := vpol.DeepCopy()
	skipped.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"jobsets.v1alpha2.jobset.x-k8s.io"}
	require.NoError(t, generate(c, skipped))
	assert.Contains(t, queue.delays, key, "expiry must be armed even when generation is skipped")
}

// TestHandleVAPGeneration_CollectsStaleVariants checks that variants the policy no longer wants are
// deleted with a UID precondition, and that the policy ends up generated.
func TestHandleVAPGeneration_CollectsStaleVariants(t *testing.T) {
	ctx := context.Background()
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, _ := generatedController(t, vpol)
	require.Equal(t, allVAPNames(), vapNames(t, kubeClient))
	// give every generated object a UID so the delete preconditions can be checked
	for _, name := range allVAPNames() {
		vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		vap.UID = types.UID("uid-" + name)
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(ctx, vap, metav1.UpdateOptions{})
		require.NoError(t, err)
		binding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, name+"-binding", metav1.GetOptions{})
		require.NoError(t, err)
		binding.UID = types.UID("uid-" + name + "-binding")
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(ctx, binding, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	refreshListers(t, c, kubeClient)
	kubeClient.ClearActions()

	narrowed := cachedAs(vpol, true)
	narrowed.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments"}
	require.NoError(t, generate(c, narrowed))

	assert.Equal(t, []string{"vpol-" + fanoutName, "vpol-" + fanoutName + "-defaults"}, vapNames(t, kubeClient))
	assert.Equal(t, []string{"vpol-" + fanoutName + "-binding", "vpol-" + fanoutName + "-defaults-binding"}, bindingNames(t, kubeClient))
	var deletes int
	for _, action := range kubeClient.Actions() {
		if del, ok := action.(clienttesting.DeleteAction); ok {
			deletes++
			require.NotNil(t, del.GetDeleteOptions().Preconditions)
			require.NotNil(t, del.GetDeleteOptions().Preconditions.UID)
			assert.Contains(t, string(*del.GetDeleteOptions().Preconditions.UID), "cronjobs")
		}
	}
	assert.Equal(t, 2, deletes, "only the cronjobs policy and binding are collected")
	assert.True(t, policyStatus(t, c, fanoutName).Generated)

	refreshListers(t, c, kubeClient)
	disabled := cachedAs(vpol, true)
	disabled.Spec.AutogenConfiguration.PodControllers.Controllers = nil
	disabled.Spec.AutogenConfiguration.PodControllers.Enabled = new(bool)
	require.NoError(t, generate(c, disabled))
	assert.Equal(t, []string{"vpol-" + fanoutName}, vapNames(t, kubeClient), "only the base pair remains when autogen is disabled")
	assert.Equal(t, []string{"vpol-" + fanoutName + "-binding"}, bindingNames(t, kubeClient))
	assert.True(t, policyStatus(t, c, fanoutName).Generated)

	refreshListers(t, c, kubeClient)
	off := cachedAs(vpol, true)
	*off.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = false
	require.NoError(t, generate(c, off))
	assert.Empty(t, vapNames(t, kubeClient))
	assert.Empty(t, bindingNames(t, kubeClient))
	assert.False(t, policyStatus(t, c, fanoutName).Generated)
}

// TestHandleVAPGeneration_PartialApplyFailure checks that a failure while creating a member keeps
// the policy not generated, even when it was generated before, and that the retry completes the set.
func TestHandleVAPGeneration_PartialApplyFailure(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, _ := newVAPTestController(t, vpol)
	queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
	c.queue = queue
	failing := true
	kubeClient.PrependReactor("create", "validatingadmissionpolicies", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if obj, ok := action.(clienttesting.CreateAction); ok && failing &&
			obj.GetObject().(metav1.Object).GetName() == "vpol-"+fanoutName+"-cronjobs" {
			return true, nil, errors.New("create exploded")
		}
		return false, nil, nil
	})

	err := generate(c, cachedAs(vpol, true))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create exploded")
	status := policyStatus(t, c, fanoutName)
	assert.False(t, status.Generated, "generated must be flipped even though the cached status said true")
	assert.Contains(t, status.GetConditionStatus().Message, "create exploded")
	assert.Equal(t, []time.Duration{10 * time.Second}, queue.allCalls["ValidatingPolicy/"+vpol.Name])

	failing = false
	refreshListers(t, c, kubeClient)
	require.NoError(t, generate(c, vpol))
	assert.Equal(t, allVAPNames(), vapNames(t, kubeClient))
	assert.Equal(t, allBindingNames(), bindingNames(t, kubeClient))
	status = policyStatus(t, c, fanoutName)
	assert.True(t, status.Generated)
	assert.Empty(t, status.GetConditionStatus().Message)
}

// TestHandleVAPGeneration_ApplyFailureStatusWriteFailure checks that both errors are returned.
func TestHandleVAPGeneration_ApplyFailureStatusWriteFailure(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments"})
	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)
	kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("binding exploded")
	})
	kyvernoClient.PrependReactor("update", "validatingpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("status exploded")
	})
	err := generate(c, vpol)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "binding exploded")
	assert.Contains(t, err.Error(), "status exploded")
}

// TestHandleVAPGeneration_CollectionFailure checks that a failed delete of a stale variant is
// returned and leaves the status alone: the set is complete, so nothing is uncovered.
func TestHandleVAPGeneration_CollectionFailure(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, kyvernoClient := generatedController(t, vpol)
	kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("delete exploded")
	})
	kyvernoClient.ClearActions()

	narrowed := cachedAs(vpol, true)
	narrowed.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments"}
	err := generate(c, narrowed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete exploded")
	assert.Empty(t, statusUpdates(kyvernoClient.Actions()), "status must not be rewritten")
}

// TestHandleVAPGeneration_SkipWritesStatusBeforeDeleting checks that a generated policy that
// becomes ungeneratable is marked not generated even when deleting its objects fails.
func TestHandleVAPGeneration_SkipWritesStatusBeforeDeleting(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, _ := generatedController(t, vpol)
	// the first delete fails, so the status must already be written when it is attempted
	kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("delete exploded")
	})

	changed := cachedAs(vpol, true)
	changed.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"jobsets.v1alpha2.jobset.x-k8s.io"}
	err := generate(c, changed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete exploded")
	status := policyStatus(t, c, fanoutName)
	assert.False(t, status.Generated, "Kyverno must be enforcing before the set is torn down")
	assert.Contains(t, status.GetConditionStatus().Message, "not built-in controller names")
}

// TestHandleVAPGeneration_SkipWritesStatusBeforeDeletingWhenCacheLags checks that the skip path
// writes generated=false before deleting even when the informer copy still says not generated,
// because the cache can lag the controller's own generated=true write.
func TestHandleVAPGeneration_SkipWritesStatusBeforeDeletingWhenCacheLags(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, _ := generatedController(t, vpol)
	// the first delete fails, so the status must already be written when it is attempted
	kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("delete exploded")
	})

	// the live status is generated=true, but the cached copy has not caught up
	changed := cachedAs(vpol, false)
	changed.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"jobsets.v1alpha2.jobset.x-k8s.io"}
	err := generate(c, changed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete exploded")
	status := policyStatus(t, c, fanoutName)
	assert.False(t, status.Generated, "Kyverno must be enforcing before the set is torn down")
}

// TestHandleVAPGeneration_SkipDeletesBaseWithUIDPrecondition checks that the by-name delete of the
// base objects carries the cached object's UID, so an object replaced after the owner check is kept.
func TestHandleVAPGeneration_SkipDeletesBaseWithUIDPrecondition(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, _ := generatedController(t, vpol)
	ctx := context.Background()
	// give the base objects distinct UIDs, so the test can tell which UID each delete carries
	baseVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName(fanoutName), metav1.GetOptions{})
	require.NoError(t, err)
	baseVAP.UID = "base-vap-uid"
	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(ctx, baseVAP, metav1.UpdateOptions{})
	require.NoError(t, err)
	baseBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(vapName(fanoutName)), metav1.GetOptions{})
	require.NoError(t, err)
	baseBinding.UID = "base-binding-uid"
	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(ctx, baseBinding, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshListers(t, c, kubeClient)
	kubeClient.ClearActions()

	changed := cachedAs(vpol, true)
	changed.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"jobsets.v1alpha2.jobset.x-k8s.io"}
	require.NoError(t, generate(c, changed))

	base := map[string]bool{vapName(fanoutName): false, constructBindingName(vapName(fanoutName)): false}
	wantUID := map[string]types.UID{vapName(fanoutName): "base-vap-uid", constructBindingName(vapName(fanoutName)): "base-binding-uid"}
	for _, action := range kubeClient.Actions() {
		del, ok := action.(clienttesting.DeleteAction)
		if !ok {
			continue
		}
		if _, isBase := base[del.GetName()]; !isBase {
			continue
		}
		base[del.GetName()] = true
		opts := del.GetDeleteOptions()
		require.NotNil(t, opts.Preconditions, "delete of %s must carry a precondition", del.GetName())
		require.NotNil(t, opts.Preconditions.UID, "delete of %s must carry a UID precondition", del.GetName())
		assert.Equal(t, wantUID[del.GetName()], *opts.Preconditions.UID, "delete of %s must carry the cached object's UID", del.GetName())
	}
	for name, deleted := range base {
		assert.True(t, deleted, "%s should have been deleted", name)
	}
}

// TestHandleVAPGeneration_LaggingInformer checks that objects that exist in the cluster but not yet
// in the informer caches are updated, and that the policy is not flipped to not generated.
func TestHandleVAPGeneration_LaggingInformer(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kubeClient, kyvernoClient := generatedController(t, vpol)
	// the listers have not seen the six objects created by the previous reconcile
	empty := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c.vapLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(empty)
	c.vapbindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	kyvernoClient.ClearActions()

	require.NoError(t, generate(c, cachedAs(vpol, true)))

	assert.Equal(t, allVAPNames(), vapNames(t, kubeClient))
	for _, update := range statusUpdates(kyvernoClient.Actions()) {
		got := update.(clienttesting.UpdateAction).GetObject().(*policiesv1beta1.ValidatingPolicy)
		assert.True(t, got.Status.Generated, "an AlreadyExists from a lagging cache must not flip the status")
	}
}

func foreignVAPObjects(owner string) []runtime.Object {
	owners := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: owner, UID: types.UID("uid-" + owner)}}
	return []runtime.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + owner + "-defaults", UID: "foreign-vap", OwnerReferences: owners}},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + owner + "-defaults-binding", UID: "foreign-binding", OwnerReferences: owners}},
	}
}

// TestHandleVAPGeneration_NameCollisions checks that objects owned by a differently named policy
// are never updated or deleted, in either direction.
func TestHandleVAPGeneration_NameCollisions(t *testing.T) {
	t.Run("a variant name taken by another policy blocks generation", func(t *testing.T) {
		vpol := fanoutVpol([]string{"deployments", "cronjobs"})
		vpol.Name = "x"
		c, kubeClient, _ := newVAPTestController(t, vpol)
		// vpol-x-defaults is owned by the policy named x-defaults
		for _, obj := range foreignVAPObjects("x") {
			switch o := obj.(type) {
			case *admissionregistrationv1.ValidatingAdmissionPolicy:
				o.OwnerReferences[0].Name = "x-defaults"
				_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(context.Background(), o, metav1.CreateOptions{})
				require.NoError(t, err)
			case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
				o.OwnerReferences[0].Name = "x-defaults"
				_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(context.Background(), o, metav1.CreateOptions{})
				require.NoError(t, err)
			}
		}
		refreshListers(t, c, kubeClient)
		kubeClient.ClearActions()

		err := generate(c, vpol)
		require.Error(t, err, "the conflict is returned so the delayed requeue keeps polling")
		assert.Contains(t, err.Error(), `name conflict: ValidatingAdmissionPolicy "vpol-x-defaults" is owned by ValidatingPolicy "x-defaults"`)
		assert.Equal(t, []string{"vpol-x-defaults"}, vapNames(t, kubeClient), "nothing is created for x")
		for _, action := range kubeClient.Actions() {
			assert.Equal(t, "list", action.GetVerb(), "no write is allowed, got %v", action)
		}
		status := policyStatus(t, c, "x")
		assert.False(t, status.Generated)
		assert.Contains(t, status.GetConditionStatus().Message, "name conflict")
	})

	t.Run("a policy with VAP generation off does not delete another policy's variant", func(t *testing.T) {
		vpol := fanoutVpol([]string{})
		vpol.Name = "x-defaults"
		*vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = false
		c, kubeClient, _ := newVAPTestController(t, vpol, foreignVAPObjects("x")...)

		require.NoError(t, generate(c, vpol))

		assert.Equal(t, []string{"vpol-x-defaults"}, vapNames(t, kubeClient))
		assert.Equal(t, []string{"vpol-x-defaults-binding"}, bindingNames(t, kubeClient))
	})

	t.Run("objects of an earlier incarnation or without an owner are adopted", func(t *testing.T) {
		vpol := fanoutVpol([]string{})
		old := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: fanoutName, UID: "previous-uid"}}
		vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + fanoutName, OwnerReferences: old}}
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + fanoutName + "-binding"}}
		c, kubeClient, _ := newVAPTestController(t, vpol, vap, binding)

		require.NoError(t, generate(c, vpol))

		got, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), vap.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Len(t, got.OwnerReferences, 1)
		assert.Equal(t, fanoutUID, got.OwnerReferences[0].UID, "the new incarnation takes the object over")
		gotBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.Background(), binding.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Len(t, gotBinding.OwnerReferences, 1)
		assert.True(t, policyStatus(t, c, fanoutName).Generated)
	})

	t.Run("an object also owned by another policy is not collected by owner UID", func(t *testing.T) {
		vpol := fanoutVpol([]string{})
		*vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = false
		owners := []metav1.OwnerReference{
			{Kind: "ValidatingPolicy", Name: fanoutName, UID: fanoutUID},
			{Kind: "ValidatingPolicy", Name: "other", UID: "uid-other"},
		}
		vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-other", UID: "shared-vap", OwnerReferences: owners}}
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-other-binding", UID: "shared-binding", OwnerReferences: owners}}
		c, kubeClient, _ := newVAPTestController(t, vpol, vap, binding)

		require.NoError(t, generate(c, vpol))

		assert.Equal(t, []string{"vpol-other"}, vapNames(t, kubeClient))
		assert.Equal(t, []string{"vpol-other-binding"}, bindingNames(t, kubeClient))
	})

	t.Run("an unowned object with a variant name blocks generation and is not taken over", func(t *testing.T) {
		vpol := fanoutVpol([]string{"deployments", "cronjobs"})
		name := variantVAPName(fanoutName, "defaults")
		vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "unowned-vap"}}
		c, kubeClient, _ := newVAPTestController(t, vpol, vap)

		err := generate(c, vpol)
		require.Error(t, err, "the conflict is returned so the delayed requeue keeps polling")
		assert.Contains(t, err.Error(), fmt.Sprintf(`name conflict: ValidatingAdmissionPolicy %q is not owned by ValidatingPolicy %q`, name, fanoutName))
		assert.Equal(t, []string{name}, vapNames(t, kubeClient), "nothing is created")
		got, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, got.OwnerReferences, "the unowned object is not adopted")
		assert.False(t, policyStatus(t, c, fanoutName).Generated)
	})

	t.Run("an unowned object with a variant name is not deleted when generation is off", func(t *testing.T) {
		vpol := fanoutVpol([]string{})
		*vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = false
		name := variantVAPName(fanoutName, "defaults")
		vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "unowned-vap"}}
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: constructBindingName(name), UID: "unowned-binding"}}
		c, kubeClient, _ := newVAPTestController(t, vpol, vap, binding)

		require.NoError(t, generate(c, vpol))

		assert.Equal(t, []string{name}, vapNames(t, kubeClient))
		assert.Equal(t, []string{constructBindingName(name)}, bindingNames(t, kubeClient))
	})

	t.Run("variants of an earlier incarnation are deleted when generation is off", func(t *testing.T) {
		vpol := fanoutVpol([]string{})
		*vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = false
		old := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: fanoutName, UID: "previous-uid"}}
		var objects []runtime.Object
		for _, group := range []string{"cronjobs", "defaults"} {
			name := variantVAPName(fanoutName, group)
			objects = append(objects,
				&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), OwnerReferences: old}},
				&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: constructBindingName(name), UID: types.UID(constructBindingName(name)), OwnerReferences: old}},
			)
		}
		c, kubeClient, _ := newVAPTestController(t, vpol, objects...)

		require.NoError(t, generate(c, vpol))

		assert.Empty(t, vapNames(t, kubeClient))
		assert.Empty(t, bindingNames(t, kubeClient))
	})
}

// TestHandleVAPGeneration_NameLength checks that a name over the API limit is a skip, not an
// endless create-error loop.
func TestHandleVAPGeneration_NameLength(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	vpol.Name = strings.Repeat("a", 240)
	c, kubeClient, _ := newVAPTestController(t, vpol)

	require.NoError(t, generate(c, vpol))

	for _, action := range kubeClient.Actions() {
		assert.NotEqual(t, "create", action.GetVerb())
	}
	status := policyStatus(t, c, vpol.Name)
	assert.False(t, status.Generated)
	assert.Contains(t, status.GetConditionStatus().Message, "exceeds 253 characters")
}

// TestHandleVAPGeneration_VariantFailurePolicy checks that the effective failure policy reaches every variant
// without changing the cached policy.
func TestHandleVAPGeneration_VariantFailurePolicy(t *testing.T) {
	ctx := withForceFailurePolicyIgnore(context.Background())
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	failure := admissionregistrationv1.Fail
	vpol.Spec.FailurePolicy = &failure
	snapshot := vpol.DeepCopy()
	c, kubeClient, _ := newVAPTestController(t, vpol)

	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	for _, name := range allVAPNames() {
		vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err, name)
		require.NotNil(t, vap.Spec.FailurePolicy, name)
		assert.Equal(t, admissionregistrationv1.Ignore, *vap.Spec.FailurePolicy, name)
	}
	assert.Equal(t, snapshot, vpol)
}

// TestReconcileDeletesVariantsForPoliciesOwnedByOtherControllers checks that variants generated for
// a policy that another controller now owns are deleted, and that another policy's are kept.
func TestReconcileDeletesVariantsForPoliciesOwnedByOtherControllers(t *testing.T) {
	ctx := context.Background()
	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", UID: "policy-uid"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: "Envoy"},
		},
	}
	own := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: "policy", UID: "policy-uid"}}
	other := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: "other", UID: "other-uid"}}
	objects := []runtime.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-policy", UID: "a", OwnerReferences: own}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-policy-defaults", UID: "b", OwnerReferences: own}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-other", UID: "c", OwnerReferences: other}},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-policy-defaults-binding", UID: "d", OwnerReferences: own}},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-other-binding", UID: "e", OwnerReferences: other}},
	}
	c, kubeClient, _ := newVAPTestController(t, vpol, objects...)

	require.NoError(t, c.reconcile(ctx, logr.Discard(), "ValidatingPolicy/policy", "", "policy"))

	assert.Equal(t, []string{"vpol-other"}, vapNames(t, kubeClient))
	assert.Equal(t, []string{"vpol-other-binding"}, bindingNames(t, kubeClient))
	for _, action := range kubeClient.Actions() {
		if del, ok := action.(clienttesting.DeleteAction); ok {
			require.NotNil(t, del.GetDeleteOptions().Preconditions, del.GetName())
		}
	}
}

// TestGeneratedNamesAreDeterministic keeps the group order, and so the apply order, stable.
func TestDesiredVAPsOrder(t *testing.T) {
	vpol := fanoutVpol(nil)
	set, skip, err := desiredVAPs(vpol, admissionregistrationv1.Fail, nil)
	require.NoError(t, err)
	require.Empty(t, skip)
	var names []string
	for _, entry := range set {
		names = append(names, entry.name)
	}
	assert.Equal(t, []string{"vpol-" + fanoutName, "vpol-" + fanoutName + "-cronjobs", "vpol-" + fanoutName + "-defaults"}, names)
	assert.Nil(t, vpol.Spec.FailurePolicy, "the cached policy must keep its own failure policy")
}

// TestHandleVAPGeneration_ServerDefaultedFieldsAreNotRewritten checks that objects the API server
// has defaulted, with rules identical to what the controller builds, cause no writes, while a
// non-default value is still corrected.
func TestHandleVAPGeneration_ServerDefaultedFieldsAreNotRewritten(t *testing.T) {
	ctx := context.Background()
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kube, _ := generatedController(t, vpol)
	policies := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	bindings := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	equivalent := admissionregistrationv1.Equivalent
	defaultMatch := func(m *admissionregistrationv1.MatchResources) {
		m.MatchPolicy = &equivalent
		m.NamespaceSelector = &metav1.LabelSelector{}
		m.ObjectSelector = &metav1.LabelSelector{}
		for _, rules := range [][]admissionregistrationv1.NamedRuleWithOperations{m.ResourceRules, m.ExcludeResourceRules} {
			for i := range rules {
				scope := admissionregistrationv1.AllScopes
				rules[i].Scope = &scope
			}
		}
	}
	vapList, err := policies.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, vapList.Items, 3)
	for i := range vapList.Items {
		defaultMatch(vapList.Items[i].Spec.MatchConstraints)
		_, err := policies.Update(ctx, &vapList.Items[i], metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	bindingList, err := bindings.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, bindingList.Items, 3)
	for i := range bindingList.Items {
		if m := bindingList.Items[i].Spec.MatchResources; m != nil {
			defaultMatch(m)
		}
		_, err := bindings.Update(ctx, &bindingList.Items[i], metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	refreshListers(t, c, kube)

	updates := func() (out []string) {
		for _, action := range kube.Actions() {
			if action.GetVerb() == "update" {
				out = append(out, action.GetResource().Resource)
			}
		}
		return out
	}
	kube.ClearActions()
	cached := cachedAs(vpol, true)
	snapshot := cached.DeepCopy()
	require.NoError(t, generate(c, cached))
	assert.Empty(t, updates(), "defaulted fields alone must not cause a write")
	assert.Equal(t, snapshot.Spec, cached.Spec, "the informer-cached policy must not be written to")

	// a value that is not the server default is drift and is corrected
	vap, err := policies.Get(ctx, "vpol-"+fanoutName+"-defaults", metav1.GetOptions{})
	require.NoError(t, err)
	exact := admissionregistrationv1.Exact
	vap.Spec.MatchConstraints.MatchPolicy = &exact
	_, err = policies.Update(ctx, vap, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshListers(t, c, kube)
	kube.ClearActions()
	require.NoError(t, generate(c, cachedAs(vpol, true)))
	assert.Equal(t, []string{"validatingadmissionpolicies"}, updates())
}
