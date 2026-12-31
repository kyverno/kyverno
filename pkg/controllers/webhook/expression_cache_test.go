package webhook

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

func BenchmarkExpressionCacheMiss(b *testing.B) {
	for _, size := range []int{10, 10000} {
		b.Run(fmt.Sprintf("stored=%d", size), func(b *testing.B) {
			cache := NewExpressionCache()
			for i := range size {
				cache.preexistingExpressions[fmt.Sprintf("request.name == '%d'", i)] = true
			}
			var worker atomic.Int64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				// A distinct name per worker keeps every lookup a miss without growing the cache.
				condition := admissionregistrationv1.MatchCondition{
					Name:       fmt.Sprintf("worker-%d", worker.Add(1)),
					Expression: "request.name == '0'",
				}
				for pb.Next() {
					cache.GetOrCompile(condition)
					cache.RemoveExpression(condition)
				}
			})
		})
	}
}

// Reproduces https://github.com/kyverno/kyverno/issues/17463: GetOrCompile (leader
// reconcile) must not read preexistingExpressions while AddExpression (informer
// callbacks) writes to it. Fails with -race, or with a fatal concurrent map error.
func TestExpressionCacheConcurrentGetOrCompileAndAddExpression(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	condition := func(i int) admissionregistrationv1.MatchCondition {
		return admissionregistrationv1.MatchCondition{
			Name:       fmt.Sprintf("cond-%d", i),
			Expression: fmt.Sprintf("request.userInfo.username != 'user-%d'", i),
		}
	}
	const n = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			cache.AddExpression(condition(i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := n; i < 2*n; i++ {
			cache.GetOrCompile(condition(i))
		}
	}()
	wg.Wait()
}

func TestExpressionCacheGetOrCompile(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	valid := admissionregistrationv1.MatchCondition{Name: "valid", Expression: "request.userInfo.username != 'foo'"}
	invalid := admissionregistrationv1.MatchCondition{Name: "invalid", Expression: "this is not cel"}

	got := cache.GetOrCompile(valid)
	assert.True(t, got.isValid)
	assert.False(t, got.isStored)
	assert.Same(t, got, cache.GetOrCompile(valid))

	assert.False(t, cache.GetOrCompile(invalid).isValid)

	cache.AddExpression(valid)
	cache.RemoveExpression(valid)
	got = cache.GetOrCompile(valid)
	assert.True(t, got.isValid)
	assert.True(t, got.isStored)
}

// A result compiled outside the lock must not overwrite an entry that AddExpression
// cached in the meantime.
func TestExpressionCachePublishKeepsEntryAddedMeanwhile(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	condition := admissionregistrationv1.MatchCondition{Name: "cond", Expression: "request.userInfo.username != 'foo'"}

	cache.AddExpression(condition)
	added := cache.GetOrCompile(condition)
	assert.True(t, added.isStored)

	stale := &compiledExpression{
		expression: condition.Expression,
		hash:       cache.hashMatchCondition(condition),
		isValid:    false,
	}
	got := cache.publish(stale)
	assert.Same(t, added, got)
	assert.Same(t, added, cache.GetOrCompile(condition))
	assert.True(t, cache.GetOrCompile(condition).isValid)
}

// AddExpression registering the same expression under another condition name after
// the snapshot changes its stored status, so the stale result must be rejected.
func TestExpressionCachePublishRejectsStaleStoredStatus(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	expression := "request.userInfo.username != 'foo'"
	renamed := admissionregistrationv1.MatchCondition{Name: "renamed", Expression: expression}
	condition := admissionregistrationv1.MatchCondition{Name: "cond", Expression: expression}

	cache.AddExpression(renamed)

	stale := &compiledExpression{
		expression: expression,
		hash:       cache.hashMatchCondition(condition),
		isValid:    false,
		isStored:   false,
	}
	assert.Nil(t, cache.publish(stale))

	recompiled := cache.GetOrCompile(condition)
	assert.True(t, recompiled.isStored)
	assert.True(t, recompiled.isValid)
}

func TestExpressionCacheTrimmedLookup(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	plain := admissionregistrationv1.MatchCondition{Name: "cond", Expression: "true"}
	padded := admissionregistrationv1.MatchCondition{Name: "cond", Expression: " true\n"}
	stale := &compiledExpression{expression: padded.Expression, hash: cache.hashMatchCondition(padded)}

	cache.AddExpression(plain)
	assert.Nil(t, cache.publish(stale))
	got := cache.GetOrCompile(padded)
	assert.True(t, got.isStored)
	assert.Equal(t, padded.Expression, got.expression)
	assert.NotSame(t, cache.GetOrCompile(plain), got)
}

func TestExpressionCachePaddedRegistrationDuringCompilation(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	condition := admissionregistrationv1.MatchCondition{Name: "cond", Expression: " true\n"}
	stale := &compiledExpression{expression: condition.Expression, hash: cache.hashMatchCondition(condition)}

	// Register between snapshot and publication under a different cache hash.
	cache.AddExpression(admissionregistrationv1.MatchCondition{Name: "other", Expression: condition.Expression})
	assert.Nil(t, cache.publish(stale))
	assert.True(t, cache.GetOrCompile(condition).isStored)
}

func TestExpressionCachePaddedExpressionAfterEviction(t *testing.T) {
	t.Parallel()
	cache := NewExpressionCache()
	condition := admissionregistrationv1.MatchCondition{Name: "cond", Expression: " true\n"}
	assert.False(t, cache.GetOrCompile(condition).isStored)
	cache.RemoveExpression(condition)
	assert.True(t, cache.GetOrCompile(condition).isStored)
}
