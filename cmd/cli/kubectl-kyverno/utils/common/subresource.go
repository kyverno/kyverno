package common

import (
	"fmt"
	"strings"
)

// ParseSubresourceName splits a subresource name of the form
// <parent>/<subresource> (e.g. deployments/scale) into its parent resource
// and subresource parts. Names without exactly one separator, or with an
// empty part, are rejected.
func ParseSubresourceName(raw string) (string, string, error) {
	parent, subresource, ok := strings.Cut(raw, "/")
	if !ok || parent == "" || subresource == "" || strings.Contains(subresource, "/") {
		return "", "", fmt.Errorf("invalid subresource name %q: expected <parent>/<subresource> (e.g. deployments/scale)", raw)
	}
	return parent, subresource, nil
}
