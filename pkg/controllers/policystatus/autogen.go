package policystatus

import (
	ivpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/autogen"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
)

// The autogen entry points are variables so tests can make them fail. None of them
// returns an error today, but their signatures allow it and the status controller
// must still write conditions when one does.
var (
	vpolAutogenFn  = vpolautogen.Autogen
	ivpolAutogenFn = ivpolautogen.Autogen
	mpolAutogenFn  = mpolautogen.Autogen
)
