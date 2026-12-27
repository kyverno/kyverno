package utils

import (
	"context"
	"strings"

	"github.com/julienschmidt/httprouter"
)

// PolicyNamesFromContext extracts non-empty policy names from the "policies" httprouter path parameter.
func PolicyNamesFromContext(ctx context.Context) []string {
	params := httprouter.ParamsFromContext(ctx)
	if params == nil {
		return nil
	}
	raw := strings.Trim(params.ByName("policies"), "/")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "/")
}
