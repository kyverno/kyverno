package engine

import (
	"context"
	"encoding/json"
	"errors"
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

type digestImageContext struct{ err error }

func (digestImageContext) AddImages(context.Context, []string, []remote.Option, []name.Option) error {
	return nil
}

func (d digestImageContext) Get(context.Context, string, []remote.Option, []name.Option) (*imagedataloader.ImageData, error) {
	if d.err != nil {
		return nil, d.err
	}
	return &imagedataloader.ImageData{Digest: aliasedDigest}, nil
}

// A policy that reads object through an alias is validated against the pod template of its
// built-in controllers. Digests must be pinned from that same template: a workload the policy
// validates would otherwise be rejected for its tag-only image, and one it excludes would be
// rejected whenever the registry cannot be reached.
func TestAliasedPolicyPinsDigestOfBuiltInController(t *testing.T) {
	for _, tc := range []struct {
		name      string
		condition string
		// exception is the match condition of a PolicyException for the policy, if any
		exception string
		applies   bool
	}{
		{name: "condition holds", condition: "cel.bind(p, object, p.spec.containers.size() > 0)", applies: true},
		{name: "pod identity holds on the synthesized Pod only", condition: "object.kind == 'Pod'", applies: true},
		{name: "condition does not hold", condition: "object.metadata.namespace == 'prod'"},
		{name: "exception matches the workload", condition: "object.kind == 'Pod'", exception: "object.kind == 'Deployment'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testAliasedDigest(t, tc.condition, tc.exception, tc.applies)
		})
	}
}

// applies is whether the policy applies to the Deployment. When it does not, no digest may be
// resolved and validation must skip it.
func testAliasedDigest(t *testing.T, condition, exception string, applies bool) {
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
	var exceptions []*policiesv1beta1.PolicyException
	if exception != "" {
		exceptions = append(exceptions, &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "exempt", Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				PolicyRefs:      []policiesv1beta1.PolicyRef{{Name: "aliased", Kind: "ImageValidatingPolicy"}},
				MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "exempt", Expression: exception}},
			},
		})
	}
	provider, err := NewProvider(iveval.NewCompiler(nil), []policiesv1beta1.ImageValidatingPolicyLike{policy}, exceptions, engine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, nsResolver, matching.NewMatcher(), nil, nil, config.NewDefaultConfiguration(false)).(*engineImpl)
	images := digestImageContext{}
	if !applies {
		images.err = errors.New("registry unavailable")
	}
	eng.newImageContext = func() (imagedataloader.ImageContext, error) { return images, nil }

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
	validate := func(image string) []engineapi.RuleStatus {
		resp, err := eng.HandleValidating(context.Background(), deployment(image), nil)
		require.NoError(t, err)
		var statuses []engineapi.RuleStatus
		for _, r := range resp.Policies {
			statuses = append(statuses, r.Result.Status())
		}
		return statuses
	}

	const tagged = "docker.io/library/nginx:1.27"
	mutated, patches, err := eng.HandleMutating(context.Background(), deployment(tagged), nil)
	require.NoError(t, err)
	for _, r := range mutated.Policies {
		assert.NotEqual(t, engineapi.RuleStatusError, r.Result.Status(), r.Result.Message())
	}

	if !applies {
		assert.Empty(t, patches)
		for _, status := range validate(tagged) {
			assert.Equal(t, engineapi.RuleStatusSkip, status)
		}
		return
	}
	require.Len(t, patches, 1)
	assert.Equal(t, "/spec/template/spec/containers/0/image", patches[0].Path)
	assert.Equal(t, tagged+"@"+aliasedDigest, patches[0].Value)
	assert.Equal(t, []engineapi.RuleStatus{engineapi.RuleStatusPass}, validate(tagged+"@"+aliasedDigest), "the pinned Deployment is admitted")
	assert.Equal(t, []engineapi.RuleStatus{engineapi.RuleStatusFail}, validate(tagged), "without the pin, verifyDigest rejects the Deployment")
}
