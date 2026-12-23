package mpol

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/breaker"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	libs "github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/libs/globalcontext"
	"github.com/kyverno/kyverno/pkg/cel/libs/http"
	"github.com/kyverno/kyverno/pkg/cel/libs/imagedata"
	"github.com/kyverno/kyverno/pkg/cel/libs/resource"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	"github.com/kyverno/kyverno/pkg/cel/utils"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	event "github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/policy"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	utilsslices "github.com/kyverno/kyverno/pkg/utils/slices"
	webhookutils "github.com/kyverno/kyverno/pkg/webhooks/utils"
	"go.uber.org/multierr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/cel/lazy"
)

type processor struct {
	kyvernoClient versioned.Interface
	client        dclient.Interface

	engine        mpolengine.Engine
	mapper        meta.RESTMapper
	context       libs.Context
	statusControl common.StatusControlInterface

	eventGen event.Interface
}

type gvkItem struct {
	gvk           schema.GroupVersionKind
	resourceNames []string
}

func NewProcessor(client dclient.Interface,
	kyvernoClient versioned.Interface,
	mpolEngine mpolengine.Engine,
	mapper meta.RESTMapper,
	context libs.Context,
	statusControl common.StatusControlInterface,
	eventGen event.Interface,
) *processor {
	return &processor{
		client:        client,
		kyvernoClient: kyvernoClient,
		engine:        mpolEngine,
		mapper:        mapper,
		context:       context,
		statusControl: statusControl,
		eventGen:      eventGen,
	}
}

func (p *processor) Process(ur *kyvernov2.UpdateRequest) error {
	var (
		err      error
		failures []error
		targets  *unstructured.UnstructuredList
	)

	mpol, err := p.GetPolicy(ur)
	if mpol == nil {
		return err
	}

	targetConstraints := mpol.GetMatchConstraints()
	if len(mpol.GetTargetMatchConstraints().ResourceRules) != 0 && mpol.GetTargetMatchConstraints().Expression == "" {
		targetConstraints = mpol.GetTargetMatchConstraints().MatchResources
	}

	if mpol.GetTargetMatchConstraints().Expression == "" {
		results := collectGVK(p.client, p.mapper, targetConstraints, mpol.GetNamespace())
		list := make([]unstructured.Unstructured, 0)
		for ns, gvks := range results {
			for r := range gvks {
				if r.gvk.Kind == "Namespace" || ns == "*" {
					ns = ""
				}

				resources, err := p.client.ListResource(context.TODO(), r.gvk.GroupVersion().String(), r.gvk.Kind, ns, targetConstraints.ObjectSelector)
				if err != nil {
					failures = append(failures, fmt.Errorf("failed to fetch targets %s for mpol %s: %v", r.gvk.String(), ur.Spec.GetPolicyKey(), err))
					continue
				}

				if len(r.resourceNames) > 0 {
					resources.Items = utilsslices.Filter(resources.Items, func(u unstructured.Unstructured) bool {
						return slices.Contains(r.resourceNames, u.GetName())
					})
				}
				list = append(list, resources.Items...)
			}
		}
		if len(list) > 0 {
			targets = &unstructured.UnstructuredList{Items: list}
		}
	} else {
		targets, err = p.getTargetsFromExpression(context.TODO(), ur, mpol)
		if err != nil {
			return err
		}
	}

	if targets == nil {
		return updateURStatus(p.statusControl, *ur, multierr.Combine(failures...), nil)
	}

	ar := ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest
	for _, target := range targets.Items {
		object := &target
		mapping, err := p.mapper.RESTMapping(target.GroupVersionKind().GroupKind(), target.GroupVersionKind().Version)
		if err != nil {
			failures = append(failures, fmt.Errorf("failed to get resource version for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}

		evaluate := func(object *unstructured.Unstructured) (mpolengine.EngineResponse, error) {
			attr := admission.NewAttributesRecord(
				object,
				nil,
				object.GroupVersionKind(),
				object.GetNamespace(),
				object.GetName(),
				mapping.Resource,
				"",
				admission.Operation(""),
				nil,
				false,
				admissionpolicy.NewUser(ar.UserInfo),
			)
			return p.engine.Evaluate(context.TODO(), attr, *ar, mpolengine.And(mpolengine.MatchNames(ur.Spec.Policy), mpolengine.Or(mpolengine.ClusteredPolicy(), mpolengine.NamespacedPolicy(attr.GetNamespace()))))
		}

		response, err := evaluate(object)
		if err != nil {
			failures = append(failures, fmt.Errorf("failed to evaluate mpol %s: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}
		if response.PatchedResource != nil {
			listedResourceVersion := object.GetResourceVersion()
			object, err = p.client.GetResource(context.TODO(), object.GetAPIVersion(), object.GetKind(), object.GetNamespace(), object.GetName())
			if err != nil {
				failures = append(failures, fmt.Errorf("failed to refresh target resource for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
				continue
			}
			// The patch above was computed from the listed copy of the target; if the target has
			// changed since, re-apply the policy to the live object so that change is not overwritten.
			if object.GetResourceVersion() != listedResourceVersion {
				response, err = evaluate(object)
				if err != nil {
					failures = append(failures, fmt.Errorf("failed to evaluate mpol %s: %v", ur.Spec.GetPolicyKey(), err))
					continue
				}
				if response.PatchedResource == nil {
					continue
				}
				if apiequality.Semantic.DeepEqual(response.PatchedResource.Object, object.Object) {
					if err := p.audit(object, &response); err != nil {
						logger.Error(err, "failed to create reports for mpol", "mpol", ur.Spec.GetPolicyKey())
					}
					continue
				}
			}
			new := response.PatchedResource
			new.SetResourceVersion(object.GetResourceVersion())
			if _, err := p.client.UpdateResource(context.TODO(), new.GetAPIVersion(), new.GetKind(), new.GetNamespace(), new.Object, false, ""); err != nil {
				failures = append(failures, fmt.Errorf("failed to update target resource for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
				continue
			}

			err := p.audit(object, &response)
			if err != nil {
				logger.Error(err, "failed to create reports for mpol", "mpol", ur.Spec.GetPolicyKey())
			}
		}
	}
	return updateURStatus(p.statusControl, *ur, multierr.Combine(failures...), nil)
}

func (p *processor) audit(object *unstructured.Unstructured, response *mpolengine.EngineResponse) error {
	allEngineResponses := make([]engineapi.EngineResponse, 0, len(response.Policies))
	reportableEngineResponses := make([]engineapi.EngineResponse, 0, len(response.Policies))
	for _, r := range response.Policies {
		engineResponse := engineapi.EngineResponse{
			Resource: *response.Resource,
			PolicyResponse: engineapi.PolicyResponse{
				Rules: r.Rules,
			},
		}
		engineResponse = engineResponse.WithPolicy(engineapi.NewMutatingPolicyFromLike(r.Policy))
		allEngineResponses = append(allEngineResponses, engineResponse)
		if reportutils.IsPolicyReportable(r.Policy) {
			reportableEngineResponses = append(reportableEngineResponses, engineResponse)
		}
	}

	events := webhookutils.GenerateEvents(allEngineResponses, false)
	p.eventGen.Add(events...)

	if !reportutils.ReportingCfg.MutateExistingReportsEnabled() {
		return nil
	}

	report := reportutils.BuildMutateExistingReport(object.GetNamespace(), object.GroupVersionKind(), object.GetName(), object.GetUID(), reportableEngineResponses...)
	if len(report.GetResults()) > 0 {
		err := breaker.GetReportsBreaker().Do(context.TODO(), func(ctx context.Context) error {
			_, err := reportutils.CreateEphemeralReport(ctx, report, p.kyvernoClient)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func collectGVK(client dclient.Interface, mapper meta.RESTMapper, m admissionregistrationv1.MatchResources, ns string) map[string]sets.Set[*gvkItem] {
	result := make(map[string]sets.Set[*gvkItem])

	gvkSet := sets.New[*gvkItem]()
	for _, rule := range m.ResourceRules {
		for _, group := range rule.APIGroups {
			for _, version := range rule.APIVersions {
				for _, resource := range rule.Resources {
					baseResource := resource
					if strings.Contains(resource, "/") {
						baseResource = strings.Split(resource, "/")[0]
					}
					gvr := schema.GroupVersionResource{
						Group:    group,
						Version:  version,
						Resource: baseResource,
					}
					gvk, err := mapper.KindFor(gvr)
					if err != nil {
						continue
					}
					gvkSet.Insert(&gvkItem{gvk: gvk, resourceNames: rule.ResourceNames})
				}
			}
		}
	}

	if ns != "" {
		namespace, err := client.GetResource(context.TODO(), "v1", "Namespace", "", ns)
		if err != nil {
			return result
		}
		result[namespace.GetName()] = gvkSet
		return result
	} else if m.NamespaceSelector != nil {
		namespaces, err := client.ListResource(context.TODO(), "v1", "Namespace", "", m.NamespaceSelector)
		if err != nil {
			return result
		}

		for _, ns := range namespaces.Items {
			result[ns.GetName()] = gvkSet
		}
	} else {
		result["*"] = gvkSet
	}
	return result
}

func updateURStatus(statusControl common.StatusControlInterface, ur kyvernov2.UpdateRequest, err error, genResources []kyvernov1.ResourceSpec) error {
	if err != nil {
		if _, err := statusControl.Failed(ur.GetName(), err.Error(), genResources); err != nil {
			return err
		}
	} else {
		if _, err := statusControl.Success(ur.GetName(), genResources); err != nil {
			return err
		}
	}
	return nil
}

func (p *processor) GetPolicy(ur *kyvernov2.UpdateRequest) (v1beta1.MutatingPolicyLike, error) {
	var mpol v1beta1.MutatingPolicyLike
	var err error

	var failures []error
	mpol, err = p.kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(context.TODO(), ur.Spec.Policy, metav1.GetOptions{})
	if err == nil {
		return mpol, nil
	}

	// Try NamespacedMutatingPolicy
	if errors.IsNotFound(err) {
		name, ns := policy.ParsePolicyKey(ur.Spec.Policy)
		mpol, err = p.kyvernoClient.PoliciesV1beta1().NamespacedMutatingPolicies(ns).Get(context.TODO(), name, metav1.GetOptions{})
		if err == nil {
			return mpol, nil
		}
	}

	failures = append(failures, fmt.Errorf("failed to fetch mpol %s: %v", ur.Spec.GetPolicyKey(), err))
	return nil, updateURStatus(p.statusControl, *ur, multierr.Combine(failures...), nil)
}

func (p *processor) getTargetsFromExpression(ctx context.Context, ur *kyvernov2.UpdateRequest, mpol v1beta1.MutatingPolicyLike) (*unstructured.UnstructuredList, error) {
	if ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest == nil ||
		ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest.Object.Raw == nil {
		return nil, fmt.Errorf("invalid update request passed, the fields needed to extract resource data are nil")
	}

	var urResource unstructured.Unstructured
	err := json.Unmarshal(ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest.Object.Raw, &urResource)
	if err != nil {
		return nil, err
	}

	originalObj, err := p.client.GetResource(ctx, urResource.GetAPIVersion(), urResource.GetKind(), urResource.GetNamespace(), urResource.GetName())
	if err != nil {
		return nil, err
	}
	pol, err := p.engine.GetCompiledPolicy(mpol.GetName())
	if err != nil {
		return nil, err
	}

	compiledVars := pol.CompiledPolicy.GetCompiledVariables()
	data := map[string]any{
		compiler.ObjectKey:        originalObj.Object,
		compiler.ResourceKey:      resource.Context{ContextInterface: p.context},
		compiler.GlobalContextKey: globalcontext.Context{ContextInterface: p.context},
		compiler.HttpKey:          http.Context{ContextInterface: http.NewHTTP(nil)},
		compiler.ImageDataKey:     imagedata.Context{ContextInterface: p.context},
	}
	vars := lazy.NewMapValue(compiler.VariablesType)
	data[compiler.VariablesKey] = vars
	for name, variable := range compiledVars {
		vars.Append(name, func(*lazy.MapValue) ref.Val {
			out, _, err := variable.ContextEval(ctx, data)
			if out != nil {
				return out
			}
			if err != nil {
				return types.WrapErr(err)
			}
			return nil
		})
	}

	unstructuredResources, err := p.getResourcesFromExpression(ctx, mpol.GetTargetMatchConstraints().Expression, mpol.GetNamespace(), data)
	if err != nil {
		return nil, err
	} else if unstructuredResources == nil {
		return nil, nil
	}

	targets := &unstructured.UnstructuredList{}

	if items, ok := unstructuredResources["items"].([]interface{}); ok {
		if len(items) == 0 {
			return nil, nil
		}

		for _, o := range items {
			m, ok := o.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("item is not a valid Kubernetes object: %#v", o)
			}

			targets.Items = append(targets.Items, unstructured.Unstructured{Object: m})
		}
		return targets, nil
	}

	targets.Items = append(targets.Items, unstructured.Unstructured{Object: unstructuredResources})
	return targets, nil
}

func (p *processor) getResourcesFromExpression(ctx context.Context, expr, policyNs string, data map[string]interface{}) (map[string]interface{}, error) {
	e, err := buildMpolTargetEvalEnv(policyNs)
	if err != nil {
		return nil, err
	}

	ast, issues := e.Compile(expr)
	if err := issues.Err(); err != nil {
		return nil, field.Invalid(nil, expr, err.Error())
	}
	if !ast.OutputType().IsExactType(types.NewMapType(types.StringType, types.AnyType)) {
		return nil, field.Invalid(nil, expr, "output type of the target selector expression must be a map")
	}
	prog, err := e.Program(ast)
	if err != nil {
		return nil, err
	}
	out, _, err := prog.ContextEval(ctx, data)
	if err != nil {
		return nil, err
	}
	unstructuredResources, err := utils.ConvertToNative[map[string]interface{}](out)
	if err != nil {
		return nil, err
	}
	return unstructuredResources, nil
}
