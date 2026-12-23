package autogen

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestApplyRewritesExpressions(t *testing.T) {
	tests := []struct {
		name   string
		expr   string
		config string
		want   string
	}{
		{
			name:   "deployments spec",
			expr:   "object.spec",
			config: "deployments",
			want:   "object.spec.template.spec",
		},
		{
			name:   "deployments oldObject spec",
			expr:   "oldObject.spec",
			config: "deployments",
			want:   "oldObject.spec.template.spec",
		},
		{
			name:   "cronjobs spec",
			expr:   "object.spec",
			config: "cronjobs",
			want:   "object.spec.jobTemplate.spec.template.spec",
		},
		{
			name:   "cronjobs oldObject spec",
			expr:   "oldObject.spec",
			config: "cronjobs",
			want:   "oldObject.spec.jobTemplate.spec.template.spec",
		},
		{
			name:   "deployments metadata is rewritten",
			expr:   "object.metadata",
			config: "deployments",
			want:   "object.spec.template.metadata",
		},
		{
			name:   "deployments metadata.labels is rewritten",
			expr:   "object.metadata.labels['app']",
			config: "deployments",
			want:   "object.spec.template.metadata.labels['app']",
		},
		{
			name:   "deployments object metadata.namespace is preserved",
			expr:   "object.metadata.namespace",
			config: "deployments",
			want:   "object.metadata.namespace",
		},
		{
			name:   "deployments oldObject metadata.namespace is preserved",
			expr:   "oldObject.metadata.namespace",
			config: "deployments",
			want:   "oldObject.metadata.namespace",
		},
		{
			name:   "cronjobs object metadata.namespace is preserved",
			expr:   "object.metadata.namespace",
			config: "cronjobs",
			want:   "object.metadata.namespace",
		},
		{
			name:   "cronjobs oldObject metadata.namespace is preserved",
			expr:   "oldObject.metadata.namespace",
			config: "cronjobs",
			want:   "oldObject.metadata.namespace",
		},
		{
			name:   "namespace membership expression is preserved (deployments)",
			expr:   "!(object.metadata.namespace in ['opencost', 'kube-system'])",
			config: "deployments",
			want:   "!(object.metadata.namespace in ['opencost', 'kube-system'])",
		},
		{
			name:   "namespace membership expression is preserved (cronjobs)",
			expr:   "!(object.metadata.namespace in ['opencost', 'kube-system'])",
			config: "cronjobs",
			want:   "!(object.metadata.namespace in ['opencost', 'kube-system'])",
		},
		{
			name:   "namespace preserved while sibling metadata fields are rewritten",
			expr:   "object.metadata.namespace == 'foo' && object.metadata.labels['team'] == 'platform'",
			config: "deployments",
			want:   "object.metadata.namespace == 'foo' && object.spec.template.metadata.labels['team'] == 'platform'",
		},
		{
			name:   "only the namespace segment is protected, not longer identifiers",
			expr:   "object.metadata.namespaceFoo",
			config: "deployments",
			want:   "object.spec.template.metadata.namespaceFoo",
		},
		{
			name:   "deployments object metadata.name is preserved",
			expr:   "object.metadata.name",
			config: "deployments",
			want:   "object.metadata.name",
		},
		{
			name:   "deployments oldObject metadata.name is preserved",
			expr:   "oldObject.metadata.name",
			config: "deployments",
			want:   "oldObject.metadata.name",
		},
		{
			name:   "cronjobs object metadata.name is preserved",
			expr:   "object.metadata.name",
			config: "cronjobs",
			want:   "object.metadata.name",
		},
		{
			name:   "cronjobs oldObject metadata.name is preserved",
			expr:   "oldObject.metadata.name",
			config: "cronjobs",
			want:   "oldObject.metadata.name",
		},
		{
			name:   "name preserved while sibling metadata fields are rewritten",
			expr:   "object.metadata.name + ' in ' + object.metadata.labels['team']",
			config: "deployments",
			want:   "object.metadata.name + ' in ' + object.spec.template.metadata.labels['team']",
		},
		{
			name:   "only the name segment is protected, not longer identifiers",
			expr:   "object.metadata.nameFoo",
			config: "deployments",
			want:   "object.spec.template.metadata.nameFoo",
		},
		{
			name:   "JSON-escaped indexed metadata.name is preserved",
			expr:   "object.metadata[\\\"name\\\"]",
			config: "deployments",
			want:   "object.metadata[\\\"name\\\"]",
		},
		{
			name:   "user content containing protected sentinel-like text is not corrupted",
			expr:   "object.metadata.labels['__KYVERNO_PROTECTED_OBJECT_METADATA_NAMESPACE__'] == 'x'",
			config: "deployments",
			want:   "object.spec.template.metadata.labels['__KYVERNO_PROTECTED_OBJECT_METADATA_NAMESPACE__'] == 'x'",
		},
		{
			name:   "cronjobs containers expression",
			expr:   "object.spec.containers.all(container, has(container.securityContext) && has(container.securityContext.allowPrivilegeEscalation) && container.securityContext.allowPrivilegeEscalation == false)",
			config: "cronjobs",
			want:   "object.spec.jobTemplate.spec.template.spec.containers.all(container, has(container.securityContext) && has(container.securityContext.allowPrivilegeEscalation) && container.securityContext.allowPrivilegeEscalation == false)",
		},
		{
			name:   "deployments containers expression",
			expr:   "object.spec.containers.all(container, has(container.securityContext) && has(container.securityContext.allowPrivilegeEscalation) && container.securityContext.allowPrivilegeEscalation == false)",
			config: "deployments",
			want:   "object.spec.template.spec.containers.all(container, has(container.securityContext) && has(container.securityContext.allowPrivilegeEscalation) && container.securityContext.allowPrivilegeEscalation == false)",
		},
		{
			name:   "deployments object.?spec is rewritten",
			expr:   "object.?spec",
			config: "deployments",
			want:   "object.?spec.template.spec",
		},
		{
			name:   "deployments oldObject.?spec is rewritten",
			expr:   "oldObject.?spec",
			config: "deployments",
			want:   "oldObject.?spec.template.spec",
		},
		{
			name:   "cronjobs object.?spec is rewritten",
			expr:   "object.?spec",
			config: "cronjobs",
			want:   "object.?spec.jobTemplate.spec.template.spec",
		},
		{
			name:   "cronjobs oldObject.?spec is rewritten",
			expr:   "oldObject.?spec",
			config: "cronjobs",
			want:   "oldObject.?spec.jobTemplate.spec.template.spec",
		},
		{
			name:   "deployments object.?metadata.?labels is rewritten",
			expr:   "object.?metadata.?labels['app']",
			config: "deployments",
			want:   "object.?spec.template.metadata.?labels['app']",
		},
		{
			name:   "deployments object.?metadata.labels is rewritten",
			expr:   "object.?metadata.labels['app']",
			config: "deployments",
			want:   "object.?spec.template.metadata.labels['app']",
		},
		{
			name:   "deployments object.metadata.?labels is rewritten",
			expr:   "object.metadata.?labels['app']",
			config: "deployments",
			want:   "object.spec.template.metadata.?labels['app']",
		},
		{
			name:   "deployments object.?metadata.?name is preserved",
			expr:   "object.?metadata.?name",
			config: "deployments",
			want:   "object.?metadata.?name",
		},
		{
			name:   "deployments oldObject.?metadata.?name is preserved",
			expr:   "oldObject.?metadata.?name",
			config: "deployments",
			want:   "oldObject.?metadata.?name",
		},
		{
			name:   "deployments object.?metadata.?namespace is preserved",
			expr:   "object.?metadata.?namespace",
			config: "deployments",
			want:   "object.?metadata.?namespace",
		},
		{
			name:   "deployments oldObject.?metadata.?namespace is preserved",
			expr:   "oldObject.?metadata.?namespace",
			config: "deployments",
			want:   "oldObject.?metadata.?namespace",
		},
		{
			name:   "cronjobs object.?metadata.?name is preserved",
			expr:   "object.?metadata.?name",
			config: "cronjobs",
			want:   "object.?metadata.?name",
		},
		{
			name:   "cronjobs object.?metadata.?namespace is preserved",
			expr:   "object.?metadata.?namespace",
			config: "cronjobs",
			want:   "object.?metadata.?namespace",
		},
		{
			name:   "optional traversal with containers expression",
			expr:   "object.?spec.?containers.orValue([]).all(c, !c.image.endsWith(':latest'))",
			config: "deployments",
			want:   "object.?spec.template.spec.?containers.orValue([]).all(c, !c.image.endsWith(':latest'))",
		},
		{
			name:   "deployments object['spec'] is rewritten",
			expr:   "object['spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[\"spec\"] is rewritten",
			expr:   "object[\"spec\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments JSON-escaped object[\\\"spec\\\"] is rewritten",
			expr:   "object[\\\"spec\\\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[?'spec'] is rewritten",
			expr:   "object[?'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[?'spec'].?containers is rewritten",
			expr:   "object[?'spec'].?containers.orValue([]).all(c, !c.image.endsWith(':latest'))",
			config: "deployments",
			want:   "object.?spec.template.spec.?containers.orValue([]).all(c, !c.image.endsWith(':latest'))",
		},
		{
			name:   "deployments object[?\"spec\"] is rewritten",
			expr:   "object[?\"spec\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments JSON-escaped object[?\\\"spec\\\"] is rewritten",
			expr:   "object[?\\\"spec\\\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments oldObject[?'spec'] is rewritten",
			expr:   "oldObject[?'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "oldObject.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "cronjobs object[?'spec'] is rewritten",
			expr:   "object[?'spec'].containers.exists(c, c.name == 'nginx')",
			config: "cronjobs",
			want:   "object.?spec.jobTemplate.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[?'metadata'][?'name'] is preserved",
			expr:   "object[?'metadata'][?'name'] == 'foo'",
			config: "deployments",
			want:   "object[?'metadata'][?'name'] == 'foo'",
		},
		{
			name:   "deployments object[?'metadata'][?'namespace'] is preserved",
			expr:   "object[?'metadata'][?'namespace'] == 'foo'",
			config: "deployments",
			want:   "object[?'metadata'][?'namespace'] == 'foo'",
		},
		{
			name:   "deployments object.?metadata[?'name'] is preserved",
			expr:   "object.?metadata[?'name'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?'name'] == 'foo'",
		},
		{
			name:   "deployments object.?metadata[?'namespace'] is preserved",
			expr:   "object.?metadata[?'namespace'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?'namespace'] == 'foo'",
		},
		{
			name:   "deployments object.?metadata[?'labels'] is rewritten",
			expr:   "object.?metadata[?'labels']['env'] == 'prod'",
			config: "deployments",
			want:   "object.?spec.template.metadata[?'labels']['env'] == 'prod'",
		},
		{
			name:   "deployments foo.?object.?spec is skipped",
			expr:   "foo.?object.?spec == true",
			config: "deployments",
			want:   "foo.?object.?spec == true",
		},
		{
			name:   "deployments request.?object.?spec is rewritten",
			expr:   "request.?object.?spec.replicas > 0",
			config: "deployments",
			want:   "request.?object.?spec.template.spec.replicas > 0",
		},
		{
			name:   "deployments object.spec.templateSpec is rewritten",
			expr:   "object.spec.templateSpec == 'foo'",
			config: "deployments",
			want:   "object.spec.template.spec.templateSpec == 'foo'",
		},
		{
			name:   "deployments object.spec.jobTemplateX is rewritten",
			expr:   "object.spec.jobTemplateX == 'foo'",
			config: "deployments",
			want:   "object.spec.template.spec.jobTemplateX == 'foo'",
		},
		{
			name:   "deployments already controller-shaped spec path is preserved",
			expr:   "object.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
			config: "deployments",
			want:   "object.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
		},
		{
			name:   "deployments already controller-shaped optional spec path is preserved",
			expr:   "object.?spec.template.spec.containers.orValue([]).size() > 0",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.orValue([]).size() > 0",
		},
		{
			name:   "deployments already controller-shaped oldObject spec path is preserved",
			expr:   "oldObject.spec.template.spec.containers.size() > 0",
			config: "deployments",
			want:   "oldObject.spec.template.spec.containers.size() > 0",
		},
		{
			name:   "cronjobs already controller-shaped spec path is preserved",
			expr:   "object.spec.jobTemplate.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
			config: "cronjobs",
			want:   "object.spec.jobTemplate.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
		},
		{
			name:   "cronjobs already controller-shaped path with has() ternary is preserved",
			expr:   "!(object.kind == 'CronJob') || (object.spec.jobTemplate.spec.template.spec.containers + (has(object.spec.jobTemplate.spec.template.spec.initContainers) ? object.spec.jobTemplate.spec.template.spec.initContainers : [])).all(c, c.image.startsWith('example/'))",
			config: "cronjobs",
			want:   "!(object.kind == 'CronJob') || (object.spec.jobTemplate.spec.template.spec.containers + (has(object.spec.jobTemplate.spec.template.spec.initContainers) ? object.spec.jobTemplate.spec.template.spec.initContainers : [])).all(c, c.image.startsWith('example/'))",
		},
		{
			name:   "deployments object[? 'spec'] with whitespace is rewritten",
			expr:   "object[? 'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object.?metadata[? 'name'] with whitespace is preserved",
			expr:   "object.?metadata[? 'name'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[? 'name'] == 'foo'",
		},
		{
			name:   "deployments object.?metadata[? 'namespace'] with whitespace is preserved",
			expr:   "object.?metadata[? 'namespace'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[? 'namespace'] == 'foo'",
		},
		{
			name:   "deployments object.metadata.labels['name'] is rewritten",
			expr:   "object.metadata.labels['name'] == 'foo'",
			config: "deployments",
			want:   "object.spec.template.metadata.labels['name'] == 'foo'",
		},
		{
			name:   "deployments object.metadata.labels.name is rewritten",
			expr:   "object.metadata.labels.name == 'foo'",
			config: "deployments",
			want:   "object.spec.template.metadata.labels.name == 'foo'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Apply([]byte(tt.expr), ReplacementsMap[ConfigsMap[tt.config].ReplacementsRef]...)
			assert.Equal(t, []byte(tt.want), got)
		})
	}
}

func TestApplyCELRewritesExpressions(t *testing.T) {
	tests := []struct {
		name   string
		expr   string
		config string
		want   string
	}{
		{
			name:   "deployments object metadata.namespace is preserved (bracket syntax)",
			expr:   "object.metadata['namespace'] == 'foo'",
			config: "deployments",
			want:   "object.metadata['namespace'] == 'foo'",
		},
		{
			name:   "deployments object metadata.namespace is preserved (double-quote bracket syntax)",
			expr:   "object.metadata[\"namespace\"] == 'foo'",
			config: "deployments",
			want:   "object.metadata[\"namespace\"] == 'foo'",
		},
		{
			name:   "metadata.name is preserved (single-quote bracket syntax)",
			expr:   "object.metadata['name'] == 'foo'",
			config: "deployments",
			want:   "object.metadata['name'] == 'foo'",
		},
		{
			name:   "metadata.name is preserved (double-quote bracket syntax)",
			expr:   "object.metadata[\"name\"] == 'foo'",
			config: "deployments",
			want:   "object.metadata[\"name\"] == 'foo'",
		},
		{
			name:   "string literals are not rewritten",
			expr:   "object.metadata.name == 'object.spec'",
			config: "deployments",
			want:   "object.metadata.name == 'object.spec'",
		},
		{
			name:   "triple quoted string literals are not rewritten",
			expr:   "object.metadata.name == '''object.spec'''",
			config: "deployments",
			want:   "object.metadata.name == '''object.spec'''",
		},
		{
			name:   "triple double quoted string literals are not rewritten",
			expr:   "object.metadata.name == \"\"\"object.spec\"\"\"",
			config: "deployments",
			want:   "object.metadata.name == \"\"\"object.spec\"\"\"",
		},
		{
			name:   "raw single quoted string literals are not rewritten",
			expr:   "object.metadata.name == r'object.spec'",
			config: "deployments",
			want:   "object.metadata.name == r'object.spec'",
		},
		{
			name:   "backtick string literals are not rewritten",
			expr:   "object.metadata.name == `object.spec`",
			config: "deployments",
			want:   "object.metadata.name == `object.spec`",
		},
		{
			name:   "escaped string literals are handled correctly",
			expr:   "object.metadata.name == 'object\\'spec' && object.spec.replicas > 0",
			config: "deployments",
			want:   "object.metadata.name == 'object\\'spec' && object.spec.template.spec.replicas > 0",
		},
		{
			name:   "prefix matches are skipped (e.g. xobject.spec)",
			expr:   "xobject.spec == true",
			config: "deployments",
			want:   "xobject.spec == true",
		},
		{
			name:   "field selects are skipped (e.g. a.object.spec)",
			expr:   "a.object.spec == true",
			config: "deployments",
			want:   "a.object.spec == true",
		},
		{
			name:   "suffix matches are skipped (e.g. object.specification)",
			expr:   "object.specification == true",
			config: "deployments",
			want:   "object.specification == true",
		},
		{
			name:   "request.object is rewritten",
			expr:   "request.object.spec.replicas > 0",
			config: "deployments",
			want:   "request.object.spec.template.spec.replicas > 0",
		},
		{
			name:   "request.oldObject is rewritten",
			expr:   "request.oldObject.spec.replicas > 0",
			config: "deployments",
			want:   "request.oldObject.spec.template.spec.replicas > 0",
		},
		{
			name:   "myrequest.object is skipped",
			expr:   "myrequest.object.spec.replicas > 0",
			config: "deployments",
			want:   "myrequest.object.spec.replicas > 0",
		},
		{
			name:   "equivalent selector forms (single quote bracket) are rewritten",
			expr:   "object['spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "equivalent selector forms (double quote bracket) are rewritten",
			expr:   "object[\"spec\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "JSON-escaped namespace paths are preserved",
			expr:   "object.metadata[\\\"namespace\\\"] == 'foo'",
			config: "deployments",
			want:   "object.metadata[\\\"namespace\\\"] == 'foo'",
		},
		{
			name:   "optional selector forms (single quote bracket) are rewritten",
			expr:   "object[?'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "optional selector forms (double quote bracket) are rewritten",
			expr:   "object[?\"spec\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "optional selector forms oldObject (single quote bracket) are rewritten",
			expr:   "oldObject[?'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "oldObject.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "optional selector forms oldObject (double quote bracket) are rewritten",
			expr:   "oldObject[?\"spec\"].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "oldObject.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "object.?metadata[?'namespace'] is preserved",
			expr:   "object.?metadata[?'namespace'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?'namespace'] == 'foo'",
		},
		{
			name:   "object.?metadata[?\"namespace\"] is preserved",
			expr:   "object.?metadata[?\"namespace\"] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?\"namespace\"] == 'foo'",
		},
		{
			name:   "object.?metadata[?'name'] is preserved",
			expr:   "object.?metadata[?'name'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?'name'] == 'foo'",
		},
		{
			name:   "object.?metadata[?\"name\"] is preserved",
			expr:   "object.?metadata[?\"name\"] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?\"name\"] == 'foo'",
		},
		{
			name:   "JSON-escaped optional metadata.name is preserved",
			expr:   "object.?metadata[?\\\"name\\\"] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?\\\"name\\\"] == 'foo'",
		},
		{
			name:   "JSON-escaped optional metadata.namespace is preserved",
			expr:   "object.?metadata[?\\\"namespace\\\"] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[?\\\"namespace\\\"] == 'foo'",
		},
		{
			name:   "request.object.?spec is rewritten",
			expr:   "request.object.?spec.replicas > 0",
			config: "deployments",
			want:   "request.object.?spec.template.spec.replicas > 0",
		},
		{
			name:   "request.?object.?spec is rewritten",
			expr:   "request.?object.?spec.replicas > 0",
			config: "deployments",
			want:   "request.?object.?spec.template.spec.replicas > 0",
		},
		{
			name:   "request.?object.spec is rewritten",
			expr:   "request.?object.spec.replicas > 0",
			config: "deployments",
			want:   "request.?object.spec.template.spec.replicas > 0",
		},
		{
			name:   "foo.?object.?spec is skipped",
			expr:   "foo.?object.?spec == true",
			config: "deployments",
			want:   "foo.?object.?spec == true",
		},
		{
			name:   "string literals containing object.?spec are not rewritten",
			expr:   "object.metadata.name == 'object.?spec'",
			config: "deployments",
			want:   "object.metadata.name == 'object.?spec'",
		},
		{
			name:   "cronjobs object.?spec is rewritten",
			expr:   "object.?spec",
			config: "cronjobs",
			want:   "object.?spec.jobTemplate.spec.template.spec",
		},
		{
			name:   "cronjobs oldObject.?spec is rewritten",
			expr:   "oldObject.?spec",
			config: "cronjobs",
			want:   "oldObject.?spec.jobTemplate.spec.template.spec",
		},
		{
			name:   "cronjobs object[?'spec'] is rewritten",
			expr:   "object[?'spec'].containers.exists(c, c.name == 'nginx')",
			config: "cronjobs",
			want:   "object.?spec.jobTemplate.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object.?metadata.?labels is rewritten",
			expr:   "object.?metadata.?labels['app']",
			config: "deployments",
			want:   "object.?spec.template.metadata.?labels['app']",
		},
		{
			name:   "deployments object.?metadata.labels is rewritten",
			expr:   "object.?metadata.labels['app']",
			config: "deployments",
			want:   "object.?spec.template.metadata.labels['app']",
		},
		{
			name:   "deployments object.metadata.?labels is rewritten",
			expr:   "object.metadata.?labels['app']",
			config: "deployments",
			want:   "object.spec.template.metadata.?labels['app']",
		},
		{
			name:   "cronjobs object.?metadata.?labels is rewritten",
			expr:   "object.?metadata.?labels['app']",
			config: "cronjobs",
			want:   "object.?spec.jobTemplate.spec.template.metadata.?labels['app']",
		},
		{
			name:   "deployments object.spec.templateSpec is rewritten in CEL",
			expr:   "object.spec.templateSpec == 'foo'",
			config: "deployments",
			want:   "object.spec.template.spec.templateSpec == 'foo'",
		},
		{
			name:   "deployments object.spec.jobTemplateX is rewritten in CEL",
			expr:   "object.spec.jobTemplateX == 'foo'",
			config: "deployments",
			want:   "object.spec.template.spec.jobTemplateX == 'foo'",
		},
		{
			name:   "deployments object[? 'spec'] with whitespace is rewritten in CEL",
			expr:   "object[? 'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments comment with apostrophe does not prevent spec rewrite in CEL",
			expr:   "// don't match\nobject.spec.replicas > 0",
			config: "deployments",
			want:   "// don't match\nobject.spec.template.spec.replicas > 0",
		},
		{
			name:   "deployments raw triple-quoted string literal is not rewritten",
			expr:   "r\"\"\"a\" object.?spec.containers \"\"\"",
			config: "deployments",
			want:   "r\"\"\"a\" object.?spec.containers \"\"\"",
		},
		{
			name:   "deployments object.metadata.labels['name'] is rewritten in CEL",
			expr:   "object.metadata.labels['name'] == 'foo'",
			config: "deployments",
			want:   "object.spec.template.metadata.labels['name'] == 'foo'",
		},
		{
			name:   "deployments object.metadata.labels.name is rewritten in CEL",
			expr:   "object.metadata.labels.name == 'foo'",
			config: "deployments",
			want:   "object.spec.template.metadata.labels.name == 'foo'",
		},
		{
			name:   "deployments object.?metadata[? 'name'] with whitespace is preserved in CEL",
			expr:   "object.?metadata[? 'name'] == 'foo'",
			config: "deployments",
			want:   "object.?metadata[? 'name'] == 'foo'",
		},
		{
			name:   "deployments object.metadata[?'name' ] with whitespace before closing bracket is preserved in CEL",
			expr:   "object.metadata[?'name' ] == 'foo'",
			config: "deployments",
			want:   "object.metadata[?'name' ] == 'foo'",
		},
		{
			name:   "deployments object.metadata[? 'name' ] with whitespace on both sides is preserved in CEL",
			expr:   "object.metadata[? 'name' ] == 'foo'",
			config: "deployments",
			want:   "object.metadata[? 'name' ] == 'foo'",
		},
		{
			name:   "deployments object.metadata[ 'name' ] with spaces is preserved in CEL",
			expr:   "object.metadata[ 'name' ] == 'foo'",
			config: "deployments",
			want:   "object.metadata[ 'name' ] == 'foo'",
		},
		{
			name:   "deployments object.metadata[ ?\"namespace\" ] with spaces is preserved in CEL",
			expr:   "object.metadata[ ?\"namespace\" ] == 'default'",
			config: "deployments",
			want:   "object.metadata[ ?\"namespace\" ] == 'default'",
		},
		{
			name:   "deployments object.metadata[?\\\"name\\\" ] with JSON escaped quote and space is preserved in CEL",
			expr:   "object.metadata[?\\\"name\\\" ] == 'foo'",
			config: "deployments",
			want:   "object.metadata[?\\\"name\\\" ] == 'foo'",
		},
		{
			name:   "deployments object.metadata[?'other' ] is rewritten to template metadata in CEL",
			expr:   "object.metadata[?'other' ] == 'foo'",
			config: "deployments",
			want:   "object.spec.template.metadata[?'other' ] == 'foo'",
		},
		{
			name:   "deployments block comment with apostrophe does not prevent spec rewrite in CEL",
			expr:   "/* don't match */ object.spec.replicas > 0",
			config: "deployments",
			want:   "/* don't match */ object.spec.template.spec.replicas > 0",
		},
		{
			name:   "deployments object[?  'spec' ] with multiple internal spaces is rewritten in CEL",
			expr:   "object[?  'spec' ].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[ ? 'spec' ] with space before ? is rewritten in CEL",
			expr:   "object[ ? 'spec' ].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[\\n  'spec'\\n] with newlines is rewritten in CEL",
			expr:   "object[\n  'spec'\n].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object [? 'spec'] with space before bracket is rewritten in CEL",
			expr:   "object [? 'spec'].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments oldObject[?  'spec' ] is rewritten in CEL",
			expr:   "oldObject[?  'spec' ].containers.exists(c, c.name == 'nginx')",
			config: "deployments",
			want:   "oldObject.?spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:   "deployments object[?  'metadata' ][?  'namespace' ] is preserved in CEL",
			expr:   "object[?  'metadata' ][?  'namespace' ] == 'default'",
			config: "deployments",
			want:   "object[?  'metadata' ][?  'namespace' ] == 'default'",
		},
		{
			name:   "deployments object[?  'metadata' ][?  'name' ] is preserved in CEL",
			expr:   "object[?  'metadata' ][?  'name' ] == 'foo'",
			config: "deployments",
			want:   "object[?  'metadata' ][?  'name' ] == 'foo'",
		},
		{
			name:   "deployments object[?  'metadata' ][?  'labels' ] is rewritten in CEL",
			expr:   "object[?  'metadata' ][?  'labels' ]['env'] == 'prod'",
			config: "deployments",
			want:   "object.?spec.template.metadata[?  'labels' ]['env'] == 'prod'",
		},
		{
			name:   "spaced field select is skipped (foo . object . spec)",
			expr:   "foo . object . spec == true",
			config: "deployments",
			want:   "foo . object . spec == true",
		},
		{
			name:   "spaced optional field select is skipped (foo .? object . spec)",
			expr:   "foo .? object . spec == true",
			config: "deployments",
			want:   "foo .? object . spec == true",
		},
		{
			name:   "spaced optional field select is skipped (foo . ? object . spec)",
			expr:   "foo . ? object . spec == true",
			config: "deployments",
			want:   "foo . ? object . spec == true",
		},
		{
			name:   "spaced request.object is rewritten (request . object . spec)",
			expr:   "request . object . spec.replicas > 0",
			config: "deployments",
			want:   "request . object.spec.template.spec.replicas > 0",
		},
		{
			name:   "spaced request.?object is rewritten (request .? object .? spec)",
			expr:   "request .? object .? spec.replicas > 0",
			config: "deployments",
			want:   "request .? object.?spec.template.spec.replicas > 0",
		},
		{
			name:   "spaced myrequest.object is skipped (myrequest . object . spec)",
			expr:   "myrequest . object . spec.replicas > 0",
			config: "deployments",
			want:   "myrequest . object . spec.replicas > 0",
		},
		{
			name:   "deployments already controller-shaped spec path is preserved",
			expr:   "object.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
			config: "deployments",
			want:   "object.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
		},
		{
			name:   "deployments already controller-shaped optional spec path is preserved",
			expr:   "object.?spec.template.spec.containers.orValue([]).size() > 0",
			config: "deployments",
			want:   "object.?spec.template.spec.containers.orValue([]).size() > 0",
		},
		{
			name:   "deployments already controller-shaped oldObject spec path is preserved",
			expr:   "oldObject.spec.template.spec.containers.size() > 0",
			config: "deployments",
			want:   "oldObject.spec.template.spec.containers.size() > 0",
		},
		{
			name:   "cronjobs already controller-shaped spec path is preserved",
			expr:   "object.spec.jobTemplate.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
			config: "cronjobs",
			want:   "object.spec.jobTemplate.spec.template.spec.containers.all(c, c.image.startsWith('example/'))",
		},
		{
			name:   "cronjobs already controller-shaped path with has() ternary is preserved",
			expr:   "!(object.kind == 'CronJob') || (object.spec.jobTemplate.spec.template.spec.containers + (has(object.spec.jobTemplate.spec.template.spec.initContainers) ? object.spec.jobTemplate.spec.template.spec.initContainers : [])).all(c, c.image.startsWith('example/'))",
			config: "cronjobs",
			want:   "!(object.kind == 'CronJob') || (object.spec.jobTemplate.spec.template.spec.containers + (has(object.spec.jobTemplate.spec.template.spec.initContainers) ? object.spec.jobTemplate.spec.template.spec.initContainers : [])).all(c, c.image.startsWith('example/'))",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ApplyCEL([]byte(tt.expr), ReplacementsMap[ConfigsMap[tt.config].ReplacementsRef]...)
			assert.Equal(t, []byte(tt.want), got)
		})
	}
}

// TestQualifyMutatingMetadataType covers the constructor type names a pod-shaped
// mutating expression carries. Metadata constructors and the constructors of
// metadata's sub-objects move under the workload's pod template; plain selectors
// stay untouched for ApplyMutatingCEL.
func TestQualifyMutatingMetadataType(t *testing.T) {
	tests := []struct {
		name   string
		config string
		expr   string
		want   string
	}{
		{
			name:   "deployments metadata constructor",
			config: "deployments",
			expr:   `Object{metadata: Object.metadata{labels: {'team': 'dev'}}}`,
			want:   `Object{metadata: Object.spec.template.metadata{labels: {'team': 'dev'}}}`,
		},
		{
			name:   "deployments metadata constructor after a line comment",
			config: "deployments",
			expr: `Object{metadata: Object.metadata // pod template metadata
{labels: {'team': 'dev'}}}`,
			want: `Object{metadata: Object.spec.template.metadata // pod template metadata
{labels: {'team': 'dev'}}}`,
		},
		{
			name:   "deployments metadata constructor after a block comment",
			config: "deployments",
			expr:   `Object{metadata: Object.metadata /* pod template metadata */ {labels: {'team': 'dev'}}}`,
			want:   `Object{metadata: Object.spec.template.metadata /* pod template metadata */ {labels: {'team': 'dev'}}}`,
		},
		{
			name:   "deployments metadata constructor after a line comment before the dot",
			config: "deployments",
			expr:   "Object{metadata: Object // the pod template metadata type\n.metadata{labels: {'team': 'dev'}}}",
			want:   "Object{metadata: Object // the pod template metadata type\n.spec.template.metadata{labels: {'team': 'dev'}}}",
		},
		{
			name:   "deployments metadata constructor after a block comment before the dot",
			config: "deployments",
			expr:   `Object{metadata: Object /* the pod template metadata type */ .metadata{labels: {'team': 'dev'}}}`,
			want:   `Object{metadata: Object /* the pod template metadata type */ .spec.template.metadata{labels: {'team': 'dev'}}}`,
		},
		{
			name:   "deployments metadata constructor with comments on both sides of the dot",
			config: "deployments",
			expr:   `Object{metadata: Object /* a */ . /* b */ metadata{labels: {'team': 'dev'}}}`,
			want:   `Object{metadata: Object /* a */  /* b */ .spec.template.metadata{labels: {'team': 'dev'}}}`,
		},
		{
			name:   "comment text in a string literal is not a type name",
			config: "deployments",
			expr:   `Object{metadata: Object.metadata{annotations: {'note': 'Object // c\n.metadata{'}}}`,
			want:   `Object{metadata: Object.spec.template.metadata{annotations: {'note': 'Object // c\n.metadata{'}}}`,
		},
		{
			name:   "deployments descendant metadata constructor",
			config: "deployments",
			expr:   `Object{metadata: Object.metadata{ownerReferences: [Object.metadata.ownerReferences{name: 'nginx'}]}}`,
			want:   `Object{metadata: Object.spec.template.metadata{ownerReferences: [Object.spec.template.metadata.ownerReferences{name: 'nginx'}]}}`,
		},
		{
			name:   "deployments descendant metadata constructor with comment trivia",
			config: "deployments",
			expr:   `Object{metadata: Object.metadata /* c */ .ownerReferences /* c */ {name: 'nginx'}}`,
			want:   `Object{metadata: Object.spec.template.metadata /* c */ .ownerReferences /* c */ {name: 'nginx'}}`,
		},
		{
			name:   "deployments metadata selector is unchanged",
			config: "deployments",
			expr:   `Object{metadata: Object.metadata.labels}`,
			want:   `Object{metadata: Object.metadata.labels}`,
		},
		{
			name:   "deployments metadata selector compared to a map literal is unchanged",
			config: "deployments",
			expr:   `Object.metadata.labels == {'team': 'dev'}`,
			want:   `Object.metadata.labels == {'team': 'dev'}`,
		},
		{
			name:   "cronjobs metadata constructor",
			config: "cronjobs",
			expr:   `Object{metadata: Object.metadata{labels: {'team': 'dev'}}}`,
			want:   `Object{metadata: Object.spec.jobTemplate.spec.template.metadata{labels: {'team': 'dev'}}}`,
		},
		{
			name:   "cronjobs descendant metadata constructor",
			config: "cronjobs",
			expr:   `Object{metadata: Object.metadata{ownerReferences: [Object.metadata.ownerReferences{name: 'nginx'}]}}`,
			want:   `Object{metadata: Object.spec.jobTemplate.spec.template.metadata{ownerReferences: [Object.spec.jobTemplate.spec.template.metadata.ownerReferences{name: 'nginx'}]}}`,
		},
		{
			name:   "string literal is not rewritten",
			config: "deployments",
			expr:   `'Object.metadata{' + string(Object.metadata{labels: {'team': 'dev'}})`,
			want:   `'Object.metadata{' + string(Object.spec.template.metadata{labels: {'team': 'dev'}})`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, string(QualifyMutatingMetadataType([]byte(tt.expr), tt.config)))
		})
	}
}

// TestApplyMutatingCELCommentsAroundSelectors covers CEL comments written around
// a selector. A comment is trivia to CEL, so it must not hide the selector from
// a rewrite, and the rewrite must carry the author's comment over instead of
// dropping it.
func TestApplyMutatingCELCommentsAroundSelectors(t *testing.T) {
	tests := []struct {
		name string
		expr string
		want string
	}{
		{
			name: "line comment before the metadata selector",
			expr: "object // the pod template metadata\n.metadata.labels",
			want: "object // the pod template metadata\n.spec.template.metadata.labels",
		},
		{
			name: "block comment before the spec selector",
			expr: "object /* the pod template spec */ .spec.replicas",
			want: "object /* the pod template spec */ .spec.template.spec.replicas",
		},
		{
			name: "comment between descendant selectors",
			expr: "object.metadata /* the pod template metadata */ .labels",
			want: "object.spec.template.metadata /* the pod template metadata */ .labels",
		},
		{
			name: "optional traversal with a comment",
			expr: "object.?metadata /* the pod template metadata */ .?labels",
			want: "object.?spec.template.metadata /* the pod template metadata */ .?labels",
		},
		{
			name: "comment text inside a string literal is not a comment",
			expr: `Object{metadata: Object.metadata{annotations: {'note': 'object // c\n.metadata.labels'}}}`,
			want: `Object{metadata: Object.metadata{annotations: {'note': 'object // c\n.metadata.labels'}}}`,
		},
		{
			name: "ordinary expression is unchanged",
			expr: "object.metadata.name == 'nginx'",
			want: "object.metadata.name == 'nginx'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, string(ApplyMutatingCEL([]byte(tt.expr), "deployments")))
		})
	}
}

// TestVariableSelectors lists the variables an expression reads, skipping
// comments and string literals and ignoring selectors of another object.
func TestVariableSelectors(t *testing.T) {
	assert.Equal(t, []string{"a", "b", "a"}, VariableSelectors([]byte(`variables.a + variables.b + variables.a`)))
	assert.Equal(t, []string{"a"}, VariableSelectors([]byte("variables /* comment */ .a")))
	assert.Equal(t, []string{"podMetadata"}, VariableSelectors([]byte(`variables.?podMetadata`)))
	assert.Equal(t, []string{"podMetadata"}, VariableSelectors([]byte(`Object{metadata: variables.?podMetadata.value()}`)))
	assert.Equal(t, []string{"podMetadata"}, VariableSelectors([]byte("variables /* comment */ .?podMetadata")))
	assert.Empty(t, VariableSelectors([]byte(`object.spec.containers + 'variables.a'`)))
	assert.Empty(t, VariableSelectors([]byte("// variables.a\nobject.spec")))
	assert.Empty(t, VariableSelectors([]byte(`scope.variables.a`)))
	assert.Empty(t, VariableSelectors([]byte(`variables`)))

	// Indirect / grouped access
	names, opaque := AnalyzeVariableSelectors([]byte(`dyn(variables).podMetadata`))
	assert.Equal(t, []string{"podMetadata"}, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`(variables).podMetadata`))
	assert.Equal(t, []string{"podMetadata"}, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`cel.bind(v, variables, v.podMetadata)`))
	assert.Empty(t, names)
	assert.True(t, opaque)

	// Scope-aware comprehension handling
	names, opaque = AnalyzeVariableSelectors([]byte(`[{'meta': 'expected'}].map(variables, variables.meta)[0]`))
	assert.Empty(t, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`[{'meta': 'expected'}].map(item, variables.meta)[0]`))
	assert.Equal(t, []string{"meta"}, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`[1].map(variables, [2].map(y, variables.meta))`))
	assert.Empty(t, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`[1].map(x, [{'meta': 'a'}].map(variables, variables.meta))`))
	assert.Empty(t, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`[{'meta': variables.realMeta}].map(variables, variables.meta)[0]`))
	assert.Equal(t, []string{"realMeta"}, names)
	assert.False(t, opaque)

	names, opaque = AnalyzeVariableSelectors([]byte(`cel.bind(variables, {'meta': 'expected'}, variables.meta)`))
	assert.Empty(t, names)
	assert.False(t, opaque)

	// Root-qualified references name the policy-level namespace, even where a
	// local binding shadows the unqualified name.
	for _, expr := range []string{
		`.variables.meta`,
		`.variables.?meta`,
		`.variables['meta']`,
		`(.variables).meta`,
		`dyn(.variables)['meta']`,
		`.dyn(.variables).meta`,
		`has(.variables.meta)`,
		`[1].map(variables, .variables.meta)`,
		`cel.bind(variables, {'meta': 'local'}, .variables.meta)`,
	} {
		names, opaque = AnalyzeVariableSelectors([]byte(expr))
		assert.Equal(t, []string{"meta"}, names, expr)
		assert.False(t, opaque, expr)
	}

	for _, expr := range []string{
		`.variables`,
		`cel.bind(v, .variables, v.meta)`,
		`[1].map(variables, dyn(.variables))`,
	} {
		names, opaque = AnalyzeVariableSelectors([]byte(expr))
		assert.Empty(t, names, expr)
		assert.True(t, opaque, expr)
	}
}

// TestRewriteVariableSelectors covers renaming variable references for one
// consumer of a generated spec, without touching comments, string literals or
// selectors of another object.
func TestRewriteVariableSelectors(t *testing.T) {
	renames := map[string]string{"podMetadata": "podMetadata__template"}
	tests := []struct {
		name string
		expr string
		want string
	}{
		{
			name: "referenced variable is renamed",
			expr: `Object{metadata: variables.podMetadata}`,
			want: `Object{metadata: variables.podMetadata__template}`,
		},
		{
			name: "optional selector is renamed",
			expr: `variables.?podMetadata`,
			want: `variables.?podMetadata__template`,
		},
		{
			name: "optional selector with value() is renamed",
			expr: `variables.?podMetadata.value()`,
			want: `variables.?podMetadata__template.value()`,
		},
		{
			name: "optional selector inside constructor expression is renamed",
			expr: `Object{metadata: variables.?podMetadata.value()}`,
			want: `Object{metadata: variables.?podMetadata__template.value()}`,
		},
		{
			name: "unrelated optional access is unchanged",
			expr: `variables.?other.orValue(object.?metadata.orValue(Object.metadata{}))`,
			want: `variables.?other.orValue(object.?metadata.orValue(Object.metadata{}))`,
		},
		{
			name: "optional selector on another object is unchanged",
			expr: `scope.variables.?podMetadata`,
			want: `scope.variables.?podMetadata`,
		},
		{
			name: "selector on a renamed variable keeps its selector",
			expr: `variables.podMetadata.labels['team']`,
			want: `variables.podMetadata__template.labels['team']`,
		},
		{
			name: "a longer variable name is not a prefix match",
			expr: `variables.podMetadataExtra`,
			want: `variables.podMetadataExtra`,
		},
		{
			name: "a variable of another object is not renamed",
			expr: `scope.variables.podMetadata`,
			want: `scope.variables.podMetadata`,
		},
		{
			name: "a variable name in a string literal is not renamed",
			expr: `'variables.podMetadata'`,
			want: `'variables.podMetadata'`,
		},
		{
			name: "a variable name in a comment is not renamed",
			expr: "// variables.podMetadata\nvariables.other",
			want: "// variables.podMetadata\nvariables.other",
		},
		{
			name: "trivia before the selector is kept",
			expr: "variables /* the pod metadata */ .podMetadata",
			want: "variables /* the pod metadata */ .podMetadata__template",
		},
		{
			name: "trivia before optional selector is kept",
			expr: "variables /* the pod metadata */ .?podMetadata",
			want: "variables /* the pod metadata */ .?podMetadata__template",
		},
		{
			name: "grouped variables selector is renamed",
			expr: `(variables).podMetadata`,
			want: `(variables).podMetadata__template`,
		},
		{
			name: "dyn(variables) selector is renamed",
			expr: `dyn(variables).podMetadata`,
			want: `dyn(variables).podMetadata__template`,
		},
		{
			name: "dyn(variables) single-quoted index is renamed",
			expr: `dyn(variables)['podMetadata']`,
			want: `dyn(variables)['podMetadata__template']`,
		},
		{
			name: "dyn(variables) double-quoted index is renamed",
			expr: `dyn(variables)["podMetadata"]`,
			want: `dyn(variables)["podMetadata__template"]`,
		},
		{
			name: "dyn(variables) raw single-quoted index is renamed",
			expr: `dyn(variables)[r'podMetadata']`,
			want: `dyn(variables)[r'podMetadata__template']`,
		},
		{
			name: "dyn(variables) uppercase raw double-quoted index is renamed",
			expr: `dyn(variables)[R"podMetadata"]`,
			want: `dyn(variables)[R"podMetadata__template"]`,
		},
		{
			name: "dyn(variables) triple-quoted index is renamed",
			expr: `dyn(variables)['''podMetadata''']`,
			want: `dyn(variables)['''podMetadata__template''']`,
		},
		{
			name: "dyn(variables) escaped unicode index is renamed",
			expr: `dyn(variables)['pod\u004detadata']`,
			want: `dyn(variables)['podMetadata__template']`,
		},
		{
			name: "variables optional raw index is renamed",
			expr: `variables[?r'podMetadata']`,
			want: `variables[?r'podMetadata__template']`,
		},
		{
			name: "has(variables.podMetadata) is renamed",
			expr: `has(variables.podMetadata)`,
			want: `has(variables.podMetadata__template)`,
		},
		{
			name: "comprehension iterator named variables is not renamed",
			expr: `[{'podMetadata': 'expected'}].map(variables, variables.podMetadata)[0]`,
			want: `[{'podMetadata': 'expected'}].map(variables, variables.podMetadata)[0]`,
		},
		{
			name: "comprehension with different iterator renames policy variables",
			expr: `[{'podMetadata': 'expected'}].map(item, variables.podMetadata)[0]`,
			want: `[{'podMetadata': 'expected'}].map(item, variables.podMetadata__template)[0]`,
		},
		{
			name: "nested comprehension keeps outer shadowed variables untouched",
			expr: `[1].map(variables, [2].map(y, variables.podMetadata))`,
			want: `[1].map(variables, [2].map(y, variables.podMetadata))`,
		},
		{
			name: "policy-level direct and optional selectors alongside shadowed variables",
			expr: `[{'a': variables.podMetadata, 'b': variables.?podMetadata}].map(variables, variables.podMetadata)[0]`,
			want: `[{'a': variables.podMetadata__template, 'b': variables.?podMetadata__template}].map(variables, variables.podMetadata)[0]`,
		},
		{
			name: "root-qualified selector is renamed",
			expr: `.variables.podMetadata`,
			want: `.variables.podMetadata__template`,
		},
		{
			name: "root-qualified optional selector is renamed",
			expr: `.variables.?podMetadata`,
			want: `.variables.?podMetadata__template`,
		},
		{
			name: "trivia after the leading dot is kept",
			expr: ". /* root */ variables /* sel */ .podMetadata",
			want: ". /* root */ variables /* sel */ .podMetadata__template",
		},
		{
			name: "grouped root-qualified selector is renamed",
			expr: `(.variables).podMetadata`,
			want: `(.variables).podMetadata__template`,
		},
		{
			name: "dyn root-qualified selector is renamed",
			expr: `dyn(.variables).podMetadata`,
			want: `dyn(.variables).podMetadata__template`,
		},
		{
			name: "dyn root-qualified index is renamed",
			expr: `dyn(.variables)['podMetadata']`,
			want: `dyn(.variables)['podMetadata__template']`,
		},
		{
			name: "root-qualified selector bypasses a shadowing iterator",
			expr: `[1].map(variables, .variables.podMetadata)`,
			want: `[1].map(variables, .variables.podMetadata__template)`,
		},
		{
			name: "root-qualified selector on another object is unchanged",
			expr: `.scope.variables.podMetadata`,
			want: `.scope.variables.podMetadata`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, string(RewriteVariableSelectors([]byte(tt.expr), renames)))
		})
	}
}

// TestRewriteVariableSelectorsWithoutRenames is a no-op rewrite: nothing to
// rename must leave the expression byte for byte as written.
func TestRewriteVariableSelectorsWithoutRenames(t *testing.T) {
	expr := "Object{metadata: variables.podMetadata} // variables.podMetadata"
	assert.Equal(t, expr, string(RewriteVariableSelectors([]byte(expr), nil)))
}

// TestReferencedVariable accepts only an expression that is, as a whole, a read
// of a policy variable.
func TestReferencedVariable(t *testing.T) {
	for _, expr := range []string{
		`variables.patch`,
		`.variables.patch`,
		"// c\n(variables.patch) // c",
		`variables['patch']`,
		`dyn(.variables)['patch']`,
	} {
		name, ok := ReferencedVariable([]byte(expr))
		assert.True(t, ok, expr)
		assert.Equal(t, "patch", name, expr)
	}
	for _, expr := range []string{
		`variables`,
		`has(variables.patch)`,
		`variables.?patch`,
		`variables[?'patch']`,
		`variables[object.metadata.name]`,
		`variables.patch.metadata`,
		`[variables.patch]`,
		`object.variables.patch`,
		`Object{metadata: variables.patch}`,
		`variables.`,
	} {
		_, ok := ReferencedVariable([]byte(expr))
		assert.False(t, ok, expr)
	}
}

// TestTypedVariableSelectors drops only the field reads that the variable's
// definition shows to hold no constructor.
func TestTypedVariableSelectors(t *testing.T) {
	definitions := map[string]string{
		"meta":   `Object.metadata{labels: {'team': 'dev'}}`,
		"root":   `Object{metadata: Object.metadata{annotations: {'a': 'b'}}}`,
		"holder": `{'labels': Object.metadata{labels: {'team': 'dev'}}}`,
		"alias":  `variables.holder`,
		"call":   `pick(Object.metadata{})`,
	}
	names, opaque := TypedVariableSelectors([]byte(`[variables.meta.labels.team, variables.root.metadata.annotations, has(variables.meta.labels.x), variables.holder.labels.labels]`), definitions)
	assert.Empty(t, names)
	assert.False(t, opaque)

	for expr, name := range map[string]string{
		`variables.meta`:             "meta",
		`variables.root.metadata`:    "root",
		`variables.holder.labels`:    "holder",
		`variables.holder.missing`:   "holder",
		`variables.alias.labels`:     "alias",
		`variables.call.labels`:      "call",
		`variables.undefined.labels`: "undefined",
	} {
		names, opaque = TypedVariableSelectors([]byte(expr), definitions)
		assert.Equal(t, []string{name}, names, expr)
		assert.False(t, opaque, expr)
	}
}
