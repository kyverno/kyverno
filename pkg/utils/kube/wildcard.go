package kube

import (
	"github.com/kyverno/kyverno/ext/wildcard"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func LabelSelectorContainsWildcard(v *metav1.LabelSelector) bool {
	if v != nil {
		for k, val := range v.MatchLabels {
			if wildcard.ContainsWildcard(k) || wildcard.ContainsWildcard(val) {
				return true
			}
		}
		for _, expr := range v.MatchExpressions {
			if wildcard.ContainsWildcard(expr.Key) {
				return true
			}
			for _, val := range expr.Values {
				if wildcard.ContainsWildcard(val) {
					return true
				}
			}
		}
	}
	return false
}
