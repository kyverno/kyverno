package main

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNewConfigurationUsesPolicyExceptions(t *testing.T) {
	t.Parallel()
	config := newConfiguration(flag.NewFlagSet("test", flag.ContinueOnError))
	assert.True(t, config.UsesPolicyExceptions(), "the deleting policy engine reads the PolicyException flags")
}
