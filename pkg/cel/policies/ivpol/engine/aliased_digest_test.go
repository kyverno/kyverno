package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	iveval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

const aliasedDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type digestImageContext struct{}

func (digestImageContext) AddImages(context.Context, []string, []remote.Option, []name.Option) error {
	return nil
}

func (digestImageContext) Get(context.Context, string, []remote.Option, []name.Option) (*imagedataloader.ImageData, error) {
	return &imagedataloader.ImageData{Digest: aliasedDigest}, nil
}

// A policy that reads object through an alias is validated against the pod template of its
// built-in controllers, which cannot pin digests. With verifyDigest and mutateDigest left at their
// defaults, a Deployment with a tag-only image must still get its digest pinned, or validation
// would reject it before the controller can create any Pod.
func TestAliasedPolicyPinsDigestOfBuiltInController(t *testing.T) {
	for _, tc := range []struct {
		name string
		// conditions are evaluated on the workload when pinning, but on the synthesized Pod when validating
		condition string
		validated bool
	}{
		{name: "condition holds", condition: "cel.bind(p, object, p.spec.containers.size() > 0)", validated: true},
		{name: "pod identity holds on the synthesized Pod only", condition: "object.kind == 'Pod'", validated: true},
		{name: "condition does not hold", condition: "cel.bind(p, object, p.spec.containers.size() == 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testAliasedDigest(t, tc.condition, tc.validated)
		})
	}
}

// validated is whether the match condition holds for the Deployment. When it does not, validation
// must not apply the policy at all, whereas digests are still pinned, which is the cost of
// dropping a condition that cannot be evaluated on the workload.
func testAliasedDigest(t *testing.T, condition string, validated bool) {
	t.Helper()
	policy := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "aliased"},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			AutogenConfiguration: &policiesv1beta1.ImageValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{"deployments"}},
			},
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}}},
			// nothing is verified here, only the digest settings are left at their defaults
			ValidationConfigurations: policiesv1alpha1.ValidationConfiguration{Required: ptr.To(false)},
			MatchImageReferences:     []policiesv1beta1.MatchImageReference{{Glob: "*"}},
			Attestors: []policiesv1beta1.Attestor{{
				Name:   "cosign",
				Cosign: &policiesv1beta1.Cosign{Key: &policiesv1beta1.Key{Data: "unused"}},
			}},
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "has-containers", Expression: condition}},
			Variables:       []admissionregistrationv1.Variable{{Name: "pod", Expression: "object"}},
			Validations:     []admissionregistrationv1.Validation{{Expression: "variables.pod.spec.containers.all(c, c.image.startsWith('docker.io/'))"}},
		},
	}
	provider, err := NewProvider(iveval.NewCompiler(nil), []policiesv1beta1.ImageValidatingPolicyLike{policy}, nil, engine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, nsResolver, matching.NewMatcher(), nil, nil, config.NewDefaultConfiguration(false)).(*engineImpl)
	eng.newImageContext = func() (imagedataloader.ImageContext, error) { return digestImageContext{}, nil }

	deployment := func(image string) engine.EngineRequest {
		raw, err := json.Marshal(map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "web", "namespace": "default"},
			"spec": map[string]any{
				"selector": map[string]any{"matchLabels": map[string]any{"app": "web"}},
				"template": map[string]any{
					"metadata": map[string]any{"labels": map[string]any{"app": "web"}},
					"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}},
				},
			},
		})
		require.NoError(t, err)
		gvr := metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
		return engine.EngineRequest{
			Request: v1.AdmissionRequest{
				Operation:       v1.Create,
				Kind:            metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
				Resource:        gvr,
				RequestResource: &gvr,
				Namespace:       "default",
				Name:            "web",
				Object:          apiruntime.RawExtension{Raw: raw},
			},
			Context: libs.NewFakeContextProvider(),
		}
	}
	validate := func(image string) *engineapi.RuleStatus {
		resp, err := eng.HandleValidating(context.Background(), deployment(image), nil)
		require.NoError(t, err)
		if !validated {
			for _, r := range resp.Policies {
				assert.Equal(t, engineapi.RuleStatusSkip, r.Result.Status(), "the policy does not apply to the Deployment")
			}
			return nil
		}
		require.Len(t, resp.Policies, 1, "the rewritten rule only pins digests and must not be validated")
		status := resp.Policies[0].Result.Status()
		return &status
	}

	const tagged = "docker.io/library/nginx:1.27"
	_, patches, err := eng.HandleMutating(context.Background(), deployment(tagged), nil)
	require.NoError(t, err)
	require.Len(t, patches, 1)
	assert.Equal(t, "/spec/template/spec/containers/0/image", patches[0].Path)
	assert.Equal(t, tagged+"@"+aliasedDigest, patches[0].Value)

	if validated {
		assert.Equal(t, engineapi.RuleStatusPass, *validate(tagged + "@" + aliasedDigest), "the pinned Deployment is admitted")
		assert.Equal(t, engineapi.RuleStatusFail, *validate(tagged), "without the pin, verifyDigest rejects the Deployment")
	} else {
		validate(tagged)
	}
}
