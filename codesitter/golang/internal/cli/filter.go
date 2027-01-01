package cli

import (
	"fmt"
	"path"
	"strings"
)

type pathFilter struct {
	excludeTests bool
	includes     []globPattern
	excludes     []globPattern
}

type globPattern struct {
	pattern      string
	basenameOnly bool
	segments     []string
}

func newPathFilter(excludeTests bool, globs []string) (pathFilter, error) {
	filter := pathFilter{excludeTests: excludeTests}
	for _, raw := range globs {
		if raw == "" {
			return pathFilter{}, fmt.Errorf("query --glob must not be empty")
		}
		exclude := false
		pattern := raw
		if strings.HasPrefix(pattern, "!") {
			exclude = true
			pattern = strings.TrimPrefix(pattern, "!")
			if pattern == "" {
				return pathFilter{}, fmt.Errorf("query --glob %q has an empty pattern", raw)
			}
		}
		glob := globPattern{pattern: pattern, basenameOnly: !strings.Contains(pattern, "/")}
		if glob.basenameOnly {
			if _, err := path.Match(pattern, ""); err != nil {
				return pathFilter{}, fmt.Errorf("invalid --glob pattern %q", raw)
			}
		} else {
			glob.segments = strings.Split(pattern, "/")
			for _, segment := range glob.segments {
				if segment == "" {
					return pathFilter{}, fmt.Errorf("invalid --glob pattern %q", raw)
				}
				if segment == "**" {
					continue
				}
				if _, err := path.Match(segment, ""); err != nil {
					return pathFilter{}, fmt.Errorf("invalid --glob pattern %q", raw)
				}
			}
		}
		if exclude {
			filter.excludes = append(filter.excludes, glob)
		} else {
			filter.includes = append(filter.includes, glob)
		}
	}
	return filter, nil
}

func (f pathFilter) allows(relPath string) bool {
	relPath = strings.TrimPrefix(strings.ReplaceAll(relPath, "\\", "/"), "./")
	if f.excludeTests && isTestPath(relPath) {
		return false
	}
	if len(f.includes) > 0 {
		included := false
		for _, glob := range f.includes {
			if matchGlob(glob, relPath) {
				included = true
				break
			}
		}
		if !included {
			return false
		}
	}
	for _, glob := range f.excludes {
		if matchGlob(glob, relPath) {
			return false
		}
	}
	return true
}

func isTestPath(relPath string) bool {
	parts := strings.Split(strings.Trim(relPath, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	base := parts[len(parts)-1]
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, "_test.go") || strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec.") {
		return true
	}
	if strings.HasSuffix(base, "Test.java") || strings.HasSuffix(base, "Tests.java") || strings.HasSuffix(base, "IT.java") {
		return true
	}
	for _, segment := range parts[:len(parts)-1] {
		switch strings.ToLower(segment) {
		case "test", "tests", "__tests__", "spec", "specs":
			return true
		}
	}
	return false
}

func matchGlob(glob globPattern, relPath string) bool {
	if glob.basenameOnly {
		matched, err := path.Match(glob.pattern, path.Base(relPath))
		return err == nil && matched
	}
	return matchGlobSegments(glob.segments, strings.Split(relPath, "/"))
}

func matchGlobSegments(pattern, parts []string) bool {
	if len(pattern) == 0 {
		return len(parts) == 0
	}
	if pattern[0] == "**" {
		if matchGlobSegments(pattern[1:], parts) {
			return true
		}
		return len(parts) > 0 && matchGlobSegments(pattern, parts[1:])
	}
	if len(parts) == 0 {
		return false
	}
	matched, err := path.Match(pattern[0], parts[0])
	if err != nil || !matched {
		return false
	}
	return matchGlobSegments(pattern[1:], parts[1:])
}
