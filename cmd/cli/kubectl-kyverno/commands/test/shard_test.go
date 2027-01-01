package test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShardFilter(t *testing.T) {
	t.Parallel()

	// Pin the assignment across checkouts and changes to the suite inventory.
	for _, root := range []string{"tests", t.TempDir()} {
		for index, want := range map[int][]string{1: {"b", "c", "e", "f"}, 2: {"a", "d"}} {
			include := shardFilter(root, index, 2)
			for _, dirs := range [][]string{{"a", "b", "c", "d", "e", "f"}, {"new", "f", "e", "d", "c", "b", "a"}} {
				var got []string
				for _, dir := range dirs {
					ok, err := include(filepath.Join(root, dir, "kyverno-test.yaml"))
					require.NoError(t, err)
					if ok && dir != "new" {
						got = append(got, dir)
					}
				}
				require.ElementsMatch(t, want, got)
			}
		}
	}
}

func TestShardFilterExactlyOnce(t *testing.T) {
	t.Parallel()

	for _, count := range []int{1, 3, 10} {
		for _, file := range []string{"kyverno-test.yaml", "team/a/kyverno-test.yaml", "team/b/kyverno-test.yaml"} {
			matches := 0
			for index := 1; index <= count; index++ {
				ok, err := shardFilter(".", index, count)(filepath.FromSlash(file))
				require.NoError(t, err)
				if ok {
					matches++
				}
			}
			require.Equal(t, 1, matches, "%s across %d shards", file, count)
		}
	}
}
