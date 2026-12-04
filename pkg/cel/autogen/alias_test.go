package autogen

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadsAliasedObject(t *testing.T) {
	t.Parallel()
	followed := []string{
		"true",
		"variables.pod.spec.hostNetwork",
		"object.spec.hostNetwork",
		"object['spec'].hostNetwork",
		"object[?'spec'].hasValue()",
		"object.?spec.?hostNetwork.orValue(false)",
		"object.metadata.name == oldObject.metadata.name",
		"object.spec.template.spec.hostNetwork",
		"has(object.spec) && .object.kind != ''",
		"(object.spec).containers.size() > 0",
		"(object.spec.replicas) > 0 && (object).kind != ''",
		"object.spec.containers.all(c, c.image != object.metadata.name)",
		"cel.bind(s, object.spec, s.hostNetwork)",
		"cel.bind(o, {'spec': {}}, has(o.spec))",
		"object.metadata.?labels.optMap(l, size(l)).orValue(0) == 0",
		"object.spec.?hostNetwork.optFlatMap(h, optional.of(h)).orValue(false)",
		"oldObject == null || object.spec == oldObject.spec",
		"(oldObject == null) || (null != object)",
		"request.object.spec.hostNetwork",
		"request.?object.?spec.?hostNetwork.orValue(false)",
		"request.oldObject == null || has(request.object)",
		"request.operation == 'CREATE' && request.userInfo.username != ''",
		"request['operation'] != ''",
		"'object.spec' != '' // (object).spec",
		"this does not parse (",
	}
	aliased := []string{
		"object",
		".object",
		"cel.bind(p, object, p.spec.hostNetwork)",
		"cel.bind(p, oldObject, p.spec.hostNetwork)",
		"dyn(object).spec.hostNetwork",
		"[object].all(o, o.spec.hostNetwork)",
		"(true ? object : object).spec.hostNetwork",
		"object[variables.key].hostNetwork",
		"cel.bind(p, request.object, p.spec.hostNetwork)",
		"cel.bind(p, request.?object, p.hasValue())",
		"cel.bind(p, request['object'], p.spec.hostNetwork)",
		"cel.bind(r, request, r.object.spec.hostNetwork)",
		"dyn(request).object.spec.hostNetwork",
		"[request].all(r, r.object.spec.hostNetwork)",
		"request[variables.key].spec.hostNetwork",
		"(object).spec.hostNetwork",
		"(object).?spec.hasValue()",
		"(object)['spec'].hostNetwork",
		"(object)[?'spec'].hasValue()",
		"(oldObject).metadata.name != ''",
		"has((object).spec)",
		"(request.object).spec.hostNetwork",
		"(request).object.spec.hostNetwork",
		"request['object'].spec.hostNetwork",
		"request[?'object'].?spec.hasValue()",
		"request // c\n.object.spec.hostNetwork",
		"object.spec.replicas > 0 && (object).spec.hostNetwork",
		"cel.bind(object, {'spec': {'hostNetwork': true}}, !object.spec.hostNetwork)",
		"cel.bind(oldObject, {'metadata': {}}, has(oldObject.metadata))",
		"cel.bind(request, {'object': {'spec': {}}}, has(request.object.spec))",
		"[{'spec': {}}].all(object, has(object.spec))",
		"optional.of({'spec': {}}).optMap(object, object.spec).hasValue()",
	}
	for _, expression := range followed {
		assert.False(t, ReadsAliasedObject(expression), expression)
	}
	for _, expression := range aliased {
		assert.True(t, ReadsAliasedObject(expression), expression)
	}
}
