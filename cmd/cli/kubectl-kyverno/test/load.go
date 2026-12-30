package test

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	extyaml "github.com/kyverno/kyverno/ext/yaml"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// FileFilter decides whether to load a matching local test file.
type FileFilter func(path string) (bool, error)

func LoadTests(dirPath string, fileName string) (TestCases, error) {
	return LoadTestsWithFilter(dirPath, fileName, nil)
}

// LoadTestsWithFilter selects files before opening them. A nil filter includes all files.
func LoadTestsWithFilter(dirPath string, fileName string, includeFile FileFilter) (TestCases, error) {
	path := filepath.Clean(dirPath)
	var tests []TestCase
	files, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.IsDir() {
			ps, err := LoadTestsWithFilter(filepath.Join(path, file.Name()), fileName, includeFile)
			if err != nil {
				return nil, err
			}
			tests = append(tests, ps...)
		} else if file.Name() == fileName {
			filePath := filepath.Join(path, fileName)
			if includeFile != nil {
				include, err := includeFile(filePath)
				if err != nil {
					return nil, err
				}
				if !include {
					continue
				}
			}
			tests = append(tests, LoadTest(nil, filePath)...)
		}
	}
	return tests, nil
}

func LoadTest(fs billy.Filesystem, path string) TestCases {
	var yamlBytes []byte
	if fs != nil {
		file, err := fs.Open(path)
		if err != nil {
			return TestCases{{
				Path: path,
				Fs:   fs,
				Err:  err,
			}}
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			return TestCases{{
				Path: path,
				Fs:   fs,
				Err:  err,
			}}
		}
		yamlBytes = data
	} else {
		data, err := os.ReadFile(path) // #nosec G304
		if err != nil {
			return TestCases{{
				Path: path,
				Fs:   fs,
				Err:  err,
			}}
		}
		yamlBytes = data
	}
	testCases := make(TestCases, 0)
	documents, err := extyaml.SplitDocuments(yamlBytes)
	if err != nil {
		testCases = append(testCases, TestCase{
			Path: path,
			Fs:   fs,
			Err:  err,
		})
		return testCases
	}
	for _, yamlBytes := range documents {
		var test v1alpha1.Test
		if err := yaml.UnmarshalStrict(yamlBytes, &test); err != nil {
			testCases = append(testCases, TestCase{
				Path: path,
				Fs:   fs,
				Err:  err,
			})
			return testCases
		}
		cleanTest(&test)
		testCases = append(testCases, TestCase{
			Path: path,
			Fs:   fs,
			Test: &test,
		})
	}
	return testCases
}

func cleanTest(test *v1alpha1.Test) {
	test.Policies = removeDuplicateStrings(test.Policies)
	test.Resources = removeDuplicateStrings(test.Resources)
	if test.JSONPayload != "" {
		if len(test.JSONPayloads) == 0 {
			test.JSONPayloads = append(test.JSONPayloads, test.JSONPayload)
		}
		test.JSONPayload = ""
	}
	// Normalize JSON payload names to strip ./ prefixes and normalize slashes,
	// so trigger keys match expected resource names in test results.
	var cleaned []string
	for _, jp := range test.JSONPayloads {
		if strings.TrimSpace(jp) != "" {
			cleaned = append(cleaned, path.Clean(jp))
		}
	}
	test.JSONPayloads = removeDuplicateStrings(cleaned)
}

func removeDuplicateStrings(strings []string) []string {
	seen := make(map[string]struct{})
	var result []string

	for _, str := range strings {
		if _, exists := seen[str]; !exists {
			seen[str] = struct{}{}
			result = append(result, str)
		}
	}
	return result
}
