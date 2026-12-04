package policystatus

import (
	ivpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/autogen"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
)

// The autogen entry points used by the status updates are variables so tests can make them fail.
var (
	vpolAutogenFn  = vpolautogen.Autogen
	ivpolAutogenFn = ivpolautogen.Autogen
	mpolAutogenFn  = mpolautogen.Autogen
)
