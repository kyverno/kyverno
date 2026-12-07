package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A git URL with a host but no path (e.g. "http://github.com") must not panic
// loadTest with a slice-bounds error on gitURL.Path[1:]; it should return an
// "invalid URL path" error instead.
func Test_loadTest_URLWithoutPath(t *testing.T) {
	_, err := loadTest("http://github.com", "kyverno-test.yaml", "")
	if err == nil {
		t.Fatal("expected an error for a URL without a path, got nil")
	}
	if !strings.Contains(err.Error(), "invalid URL path") {
		t.Fatalf("expected an \"invalid URL path\" error, got: %v", err)
	}
}

func Test_loadTest_FilePath(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "kyverno-test.yaml")
	if err := os.WriteFile(filePath, []byte("apiVersion: cli.kyverno.io/v1alpha1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := loadTest(filePath, "kyverno-test.yaml", "")
	if err == nil {
		t.Fatal("expected an error for a file path, got nil")
	}
	if !strings.Contains(err.Error(), "expected a directory") {
		t.Fatalf("expected an \"expected a directory\" error, got: %v", err)
	}
}
