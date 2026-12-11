package imageverify

import (
	"errors"
	"fmt"
	"sync"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
)

var errAttestorPanic = errors.New("attestor verification panicked")

type attestorDiag struct {
	attestor string
	err      error
}

type attestorOutcome[T any] struct {
	verified bool
	extra    T
	err      error
}

func invokeAttestorSafe[T any](fn func(v1beta1.Attestor) (bool, T, error), att v1beta1.Attestor) (outcome attestorOutcome[T]) {
	defer func() {
		if r := recover(); r != nil {
			outcome = attestorOutcome[T]{
				err: fmt.Errorf("%w: %v", errAttestorPanic, r),
			}
		}
	}()
	ok, extra, err := fn(att)
	return attestorOutcome[T]{
		verified: ok,
		extra:    extra,
		err:      err,
	}
}

// verifyAttestorsConcurrently runs fn for every attestor and aggregates
// verified counts, diagnostics, and extra outputs in deterministic attestor
// slice order. For 0 or 1 attestor it executes inline without spawning a goroutine.
func verifyAttestorsConcurrently[T any](
	attestors []v1beta1.Attestor,
	fn func(v1beta1.Attestor) (bool, T, error),
) (count int, diags []attestorDiag, extras []T) {
	if len(attestors) == 0 {
		return 0, nil, nil
	}
	if len(attestors) == 1 {
		outcome := invokeAttestorSafe(fn, attestors[0])
		if outcome.err != nil {
			diags = append(diags, attestorDiag{attestor: attestors[0].Name, err: outcome.err})
			return 0, diags, nil
		}
		if outcome.verified {
			count = 1
			extras = append(extras, outcome.extra)
		}
		return count, nil, extras
	}

	outcomes := make([]attestorOutcome[T], len(attestors))
	var wg sync.WaitGroup
	wg.Add(len(attestors))
	for i, attestor := range attestors {
		go func(idx int, att v1beta1.Attestor) {
			defer wg.Done()
			outcomes[idx] = invokeAttestorSafe(fn, att)
		}(i, attestor)
	}
	wg.Wait()

	for i, outcome := range outcomes {
		if outcome.err != nil {
			diags = append(diags, attestorDiag{attestor: attestors[i].Name, err: outcome.err})
		} else if outcome.verified {
			count++
			extras = append(extras, outcome.extra)
		}
	}
	return count, diags, extras
}

func notaryCerts(attestor v1beta1.Attestor) (certs, tsaCerts string) {
	if attestor.Notary == nil {
		return "", ""
	}
	if attestor.Notary.Certs != nil {
		certs = attestor.Notary.Certs.Value
	}
	if attestor.Notary.TSACerts != nil {
		tsaCerts = attestor.Notary.TSACerts.Value
	}
	return certs, tsaCerts
}
