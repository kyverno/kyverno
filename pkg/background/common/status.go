package common

import (
	"context"

	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	kyvernov2listers "github.com/kyverno/kyverno/pkg/client/listers/kyverno/v2"
)

// StatusControlInterface provides interface to update status subresource
type StatusControlInterface interface {
	Failed(name string, message string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error)
	Success(name string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error)
	Skip(name string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error)
}

// statusControl is default implementation of StatusControlInterface
type statusControl struct {
	ctx      context.Context //nolint:containedctx // This adapter is scoped to one reconciliation and bounds all of its status writes.
	client   versioned.Interface
	urLister kyvernov2listers.UpdateRequestNamespaceLister
}

func NewStatusControl(client versioned.Interface, urLister kyvernov2listers.UpdateRequestNamespaceLister) StatusControlInterface {
	return NewStatusControlWithContext(context.Background(), client, urLister)
}

// NewStatusControlWithContext binds status writes to the reconciliation deadline.
func NewStatusControlWithContext(ctx context.Context, client versioned.Interface, urLister kyvernov2listers.UpdateRequestNamespaceLister) StatusControlInterface {
	return &statusControl{
		ctx:      ctx,
		client:   client,
		urLister: urLister,
	}
}

// Failed sets ur status.state to failed with message
func (sc *statusControl) Failed(name, message string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return UpdateStatus(sc.ctx, sc.client, sc.urLister, name, kyvernov2.Failed, message, genResources)
}

// Success sets the ur status.state to completed and clears message
func (sc *statusControl) Success(name string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return UpdateStatus(sc.ctx, sc.client, sc.urLister, name, kyvernov2.Completed, "", genResources)
}

// Skip sets the ur status.state to skip and clears the message
func (sc *statusControl) Skip(name string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return UpdateStatus(sc.ctx, sc.client, sc.urLister, name, kyvernov2.Skip, "", genResources)
}
