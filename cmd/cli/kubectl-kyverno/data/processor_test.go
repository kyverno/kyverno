package data

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/restmapper"
)

func TestInjectProcessorReplacesPreviousProcessor(t *testing.T) {
	previous := GetProcessor()
	defer InjectProcessor(previous)

	first := NewCRDProcessor([]*restmapper.APIGroupResources{{Group: metav1.APIGroup{Name: "first"}}})
	second := NewCRDProcessor([]*restmapper.APIGroupResources{{Group: metav1.APIGroup{Name: "second"}}})

	InjectProcessor(first)
	if GetProcessor() != first {
		t.Fatal("expected the first injected processor to be active")
	}
	InjectProcessor(second)
	if GetProcessor() != second {
		t.Fatal("expected the second injected processor to replace the first")
	}
}
