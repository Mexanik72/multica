package migrations

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSortFilesOrdersByNumericPrefix(t *testing.T) {
	dir := filepath.Join("server", "migrations")
	files := func(names ...string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = filepath.Join(dir, name)
		}
		return out
	}
	// Historical duplicates (036) keep their name order; 1000 goes after 999,
	// not between 099 and 100 as a plain string sort puts it.
	up := files(
		"036_a.up.sql",
		"036_b.up.sql",
		"099_c.up.sql",
		"100_d.up.sql",
		"999_e.up.sql",
		"1000_f.up.sql",
		"1001_g.up.sql",
		"10000_h.up.sql",
		"notes.up.sql",
	)

	for _, direction := range []string{"up", "down"} {
		want := slices.Clone(up)
		if direction == "down" {
			slices.Reverse(want)
		}
		got := slices.Clone(up)
		slices.Sort(got)
		SortFiles(got, direction)
		if !slices.Equal(got, want) {
			t.Errorf("%s: SortFiles = %v, want %v", direction, got, want)
		}
	}
}

func TestMigrationFilesApplyInNumericOrder(t *testing.T) {
	for _, direction := range []string{"up", "down"} {
		files := migrationFilesForLint(t, "*."+direction+".sql")
		SortFiles(files, direction)
		previous := -1
		if direction == "down" {
			slices.Reverse(files)
		}
		lastFork := -1
		for _, file := range files {
			name := filepath.Base(file)
			if suffix, fork := strings.CutPrefix(name, "z_fork_"); fork {
				number, ok := numericPrefix(suffix)
				if !ok || number <= lastFork {
					t.Fatalf("%s: invalid fork migration order at %s after %d", direction, name, lastFork)
				}
				lastFork = number
				continue
			}
			if lastFork >= 0 {
				t.Fatalf("%s: %s applies after fork migrations", direction, name)
			}
			number, ok := numericPrefix(name)
			if !ok {
				t.Fatalf("%s has no numeric prefix", file)
			}
			if number < previous {
				t.Fatalf("%s: %s applies after migration %d", direction, filepath.Base(file), previous)
			}
			previous = number
		}
	}
}
