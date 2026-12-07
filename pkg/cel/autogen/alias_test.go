package autogen

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadsAliasedObject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		expression string
		want       bool
	}{
		{name: "constant", expression: "true", want: false},
		{name: "variable_field", expression: "variables.pod.spec.hostNetwork", want: false},
		{name: "object_field", expression: "object.spec.hostNetwork", want: false},
		{name: "index_spec", expression: "object['spec'].hostNetwork", want: false},
		{name: "optional_index_spec", expression: "object[?'spec'].hasValue()", want: false},
		{name: "optional_select_spec", expression: "object.?spec.?hostNetwork.orValue(false)", want: false},
		{name: "object_and_old_metadata", expression: "object.metadata.name == oldObject.metadata.name", want: false},
		{name: "nested_template_spec", expression: "object.spec.template.spec.hostNetwork", want: false},
		{name: "has_and_root_qualified", expression: "has(object.spec) && .object.kind != ''", want: false},
		{name: "parenthesized_selection", expression: "(object.spec).containers.size() > 0", want: false},
		{name: "parenthesized_root_with_other_field", expression: "(object.spec.replicas) > 0 && (object).kind != ''", want: false},
		{name: "comprehension_over_spec", expression: "object.spec.containers.all(c, c.image != object.metadata.name)", want: false},
		{name: "bound_spec", expression: "cel.bind(s, object.spec, s.hostNetwork)", want: false},
		{name: "bound_unrelated_name", expression: "cel.bind(o, {'spec': {}}, has(o.spec))", want: false},
		{name: "optmap_on_metadata", expression: "object.metadata.?labels.optMap(l, size(l)).orValue(0) == 0", want: false},
		{name: "optflatmap_on_spec", expression: "object.spec.?hostNetwork.optFlatMap(h, optional.of(h)).orValue(false)", want: false},
		{name: "old_object_null_check", expression: "oldObject == null || object.spec == oldObject.spec", want: false},
		{name: "parenthesized_null_check", expression: "(oldObject == null) || (null != object)", want: false},
		{name: "request_object_field", expression: "request.object.spec.hostNetwork", want: false},
		{name: "request_optional_object", expression: "request.?object.?spec.?hostNetwork.orValue(false)", want: false},
		{name: "request_null_check_and_has", expression: "request.oldObject == null || has(request.object)", want: false},
		{name: "request_other_fields", expression: "request.operation == 'CREATE' && request.userInfo.username != ''", want: false},
		{name: "request_index_other_field", expression: "request['operation'] != ''", want: false},
		{name: "text_in_string_and_comment", expression: "'object.spec' != '' // (object).spec", want: false},
		{name: "unparsable_expression_is_not_reported", expression: "this does not parse (", want: false},
		{name: "object_value", expression: "object", want: true},
		{name: "root_qualified_object_value", expression: ".object", want: true},
		{name: "bound_object", expression: "cel.bind(p, object, p.spec.hostNetwork)", want: true},
		{name: "bound_old_object", expression: "cel.bind(p, oldObject, p.spec.hostNetwork)", want: true},
		{name: "dyn_object", expression: "dyn(object).spec.hostNetwork", want: true},
		{name: "object_in_list", expression: "[object].all(o, o.spec.hostNetwork)", want: true},
		{name: "object_in_ternary", expression: "(true ? object : object).spec.hostNetwork", want: true},
		{name: "dynamic_index", expression: "object[variables.key].hostNetwork", want: true},
		{name: "bound_request_object", expression: "cel.bind(p, request.object, p.spec.hostNetwork)", want: true},
		{name: "bound_optional_request_object", expression: "cel.bind(p, request.?object, p.hasValue())", want: true},
		{name: "bound_indexed_request_object", expression: "cel.bind(p, request['object'], p.spec.hostNetwork)", want: true},
		{name: "bound_request", expression: "cel.bind(r, request, r.object.spec.hostNetwork)", want: true},
		{name: "dyn_request", expression: "dyn(request).object.spec.hostNetwork", want: true},
		{name: "request_in_list", expression: "[request].all(r, r.object.spec.hostNetwork)", want: true},
		{name: "dynamic_request_index", expression: "request[variables.key].spec.hostNetwork", want: true},
		{name: "parenthesized_object_spec", expression: "(object).spec.hostNetwork", want: true},
		{name: "parenthesized_object_optional_spec", expression: "(object).?spec.hasValue()", want: true},
		{name: "parenthesized_object_index", expression: "(object)['spec'].hostNetwork", want: true},
		{name: "parenthesized_object_optional_index", expression: "(object)[?'spec'].hasValue()", want: true},
		{name: "parenthesized_old_object_metadata", expression: "(oldObject).metadata.name != ''", want: true},
		{name: "parenthesized_has", expression: "has((object).spec)", want: true},
		{name: "parenthesized_request_object", expression: "(request.object).spec.hostNetwork", want: true},
		{name: "parenthesized_request", expression: "(request).object.spec.hostNetwork", want: true},
		{name: "indexed_request_object", expression: "request['object'].spec.hostNetwork", want: true},
		{name: "optional_indexed_request_object", expression: "request[?'object'].?spec.hasValue()", want: true},
		{name: "comment_inside_request_object", expression: "request // c\n.object.spec.hostNetwork", want: true},
		{name: "one_followed_and_one_missed_read", expression: "object.spec.replicas > 0 && (object).spec.hostNetwork", want: true},
		{name: "shadowed_object_by_bind", expression: "cel.bind(object, {'spec': {'hostNetwork': true}}, !object.spec.hostNetwork)", want: true},
		{name: "shadowed_old_object_by_bind", expression: "cel.bind(oldObject, {'metadata': {}}, has(oldObject.metadata))", want: true},
		{name: "shadowed_request_by_bind", expression: "cel.bind(request, {'object': {'spec': {}}}, has(request.object.spec))", want: true},
		{name: "shadowed_object_by_comprehension", expression: "[{'spec': {}}].all(object, has(object.spec))", want: true},
		{name: "shadowed_object_by_optmap", expression: "optional.of({'spec': {}}).optMap(object, object.spec).hasValue()", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ReadsAliasedObject(tt.expression), tt.expression)
		})
	}
}

func TestReadsAliasedObjectMutating(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		expression string
		want       bool
	}{
		{name: "bound_namespace", expression: `cel.bind(p, object, p.metadata.namespace == "default")`, want: false},
		{name: "bound_name_and_kind", expression: `cel.bind(p, object, p.metadata.name != "" && p.kind == "Pod")`, want: false},
		{name: "bound_optional_namespace", expression: `cel.bind(p, object, p.?metadata.?namespace.orValue("") == "default")`, want: false},
		{name: "bound_request_object_namespace", expression: `cel.bind(p, request.object, p.metadata.namespace == "default")`, want: false},
		{name: "bound_namespace_with_direct_spec", expression: `cel.bind(p, object, p.metadata.namespace == "default" && object.spec.containers.size() > 0)`, want: false},
		{name: "bound_spec", expression: "cel.bind(p, object, p.spec.hostNetwork)", want: true},
		{name: "bound_spec_then_namespace", expression: `cel.bind(p, object, p.spec.containers.size() > 0 && p.metadata.namespace == "default")`, want: true},
		{name: "bound_namespace_then_spec", expression: `cel.bind(p, object, p.metadata.namespace == "default" && p.spec.containers.size() > 0)`, want: true},
		{name: "bound_namespace_then_labels", expression: `cel.bind(p, object, p.metadata.namespace == "default" && "app" in p.metadata.labels)`, want: true},
		{name: "bound_labels", expression: `cel.bind(p, object, "app" in p.metadata.labels)`, want: true},
		{name: "bound_annotations", expression: `cel.bind(p, object, p.metadata.?annotations.hasValue())`, want: true},
		{name: "bound_whole_metadata", expression: "cel.bind(p, object, size(p.metadata) > 0)", want: true},
		{name: "bound_has_metadata", expression: "cel.bind(p, object, has(p.metadata))", want: true},
		{name: "bound_value", expression: "cel.bind(p, object, p == null)", want: true},
		{name: "bound_namespace_then_value", expression: `cel.bind(p, object, p.metadata.namespace == "default" && dyn(p).spec.hostNetwork)`, want: true},
		{name: "bound_name_shadowed", expression: `cel.bind(p, object, cel.bind(p, {"spec": {}}, has(p.spec)))`, want: true},
		{name: "dyn_object_namespace", expression: `dyn(object).metadata.namespace == "default"`, want: false},
		{name: "dyn_request_object_name", expression: `dyn(request.object).metadata.name != ""`, want: false},
		{name: "bound_dyn_object_namespace", expression: `cel.bind(p, dyn(object), p.metadata.namespace == "default")`, want: false},
		{name: "dyn_of_binding_namespace", expression: `cel.bind(p, object, dyn(p).metadata.namespace == "default")`, want: false},
		{name: "dyn_object_spec", expression: "dyn(object).spec.hostNetwork", want: true},
		{name: "dyn_object_labels", expression: `"app" in dyn(object).metadata.labels`, want: true},
		{name: "dyn_object_namespace_then_spec", expression: `dyn(object).metadata.namespace == "default" && dyn(object).spec.hostNetwork`, want: true},
		{name: "dyn_object_value", expression: "dyn(object) == null", want: true},
		{name: "bound_dyn_object_spec", expression: "cel.bind(p, dyn(object), p.spec.hostNetwork)", want: true},
		{name: "direct_read", expression: "object.spec.hostNetwork", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ReadsAliasedObjectMutating(tt.expression), tt.expression)
		})
	}
}
