package report

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

func newTestPolicy(name, resourceVersion string) engineapi.GenericPolicy {
	return engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			ResourceVersion: resourceVersion,
		},
	})
}

func Test_SelectorResourceUidEquals_matches(t *testing.T) {
	t.Parallel()
	uid := types.UID("12345-abcde")

	selector, err := SelectorResourceUidEquals(uid)

	assert.NoError(t, err)
	assert.Equal(t, LabelResourceUid+"=12345-abcde", selector.String())
	assert.True(t, selector.Matches(labels.Set{LabelResourceUid: "12345-abcde"}))
}

func Test_SelectorResourceUidEquals_does_not_match(t *testing.T) {
	t.Parallel()
	uid := types.UID("12345-abcde")

	selector, err := SelectorResourceUidEquals(uid)

	assert.NoError(t, err)
	assert.False(t, selector.Matches(labels.Set{LabelResourceUid: "other-uid"}))
	assert.False(t, selector.Matches(labels.Set{}))
}

func Test_SelectorPolicyDoesNotExist_matches(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "1")

	selector, err := SelectorPolicyDoesNotExist(policy)

	assert.NoError(t, err)
	assert.Equal(t, "!"+PolicyLabel(policy), selector.String())
	assert.True(t, selector.Matches(labels.Set{}))
	assert.True(t, selector.Matches(labels.Set{LabelPrefixValidatingPolicy + "other-policy": "1"}))
}

func Test_SelectorPolicyDoesNotExist_does_not_match(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "1")

	selector, err := SelectorPolicyDoesNotExist(policy)

	assert.NoError(t, err)
	assert.False(t, selector.Matches(labels.Set{PolicyLabel(policy): "1"}))
}

func Test_SelectorPolicyExists_matches(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "1")

	selector, err := SelectorPolicyExists(policy)

	assert.NoError(t, err)
	assert.Equal(t, PolicyLabel(policy), selector.String())
	assert.True(t, selector.Matches(labels.Set{PolicyLabel(policy): "1"}))
}

func Test_SelectorPolicyExists_does_not_match(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "1")

	selector, err := SelectorPolicyExists(policy)

	assert.NoError(t, err)
	assert.False(t, selector.Matches(labels.Set{}))
	assert.False(t, selector.Matches(labels.Set{LabelPrefixValidatingPolicy + "other-policy": "1"}))
}

func Test_SelectorPolicyNotEquals_matches(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "42")

	selector, err := SelectorPolicyNotEquals(policy)

	assert.NoError(t, err)
	assert.Equal(t, PolicyLabel(policy)+"!=42", selector.String())
	assert.True(t, selector.Matches(labels.Set{PolicyLabel(policy): "41"}))
	assert.True(t, selector.Matches(labels.Set{}))
}

func Test_SelectorPolicyNotEquals_does_not_match(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "42")

	selector, err := SelectorPolicyNotEquals(policy)

	assert.NoError(t, err)
	assert.False(t, selector.Matches(labels.Set{PolicyLabel(policy): "42"}))
}

func Test_SelectorResourceUidEquals_invalid_uid(t *testing.T) {
	t.Parallel()

	_, err := SelectorResourceUidEquals(types.UID("invalid uid!"))

	assert.Error(t, err)
}

func Test_SelectorPolicyDoesNotExist_invalid_policy_name(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("invalid name!", "1")

	_, err := SelectorPolicyDoesNotExist(policy)

	assert.Error(t, err)
}

func Test_SelectorPolicyExists_invalid_policy_name(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("invalid name!", "1")

	_, err := SelectorPolicyExists(policy)

	assert.Error(t, err)
}

func Test_SelectorPolicyNotEquals_invalid_resource_version(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("require-labels", "invalid rv!")

	_, err := SelectorPolicyNotEquals(policy)

	assert.Error(t, err)
}
