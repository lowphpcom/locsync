package main

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// Only the original patterns travel over the wire. Compile them before a scan
// or a receive pass, never once per file.
type Exclusions struct {
	ExcludeFiles []string `json:"exclude_files,omitempty"`
	ExcludeDirs  []string `json:"exclude_dirs,omitempty"`
}

type exclusionRule struct {
	regex    *regexp.Regexp
	name     string
	segments []string
}
type exclusionRules struct{ files, dirs []exclusionRule }

func compileRules(field string, patterns []string) ([]exclusionRule, error) {
	rules := make([]exclusionRule, 0, len(patterns))
	for i, p := range patterns {
		invalid := func(reason string) error { return fmt.Errorf("files.%s[%d] %q: %s", field, i, p, reason) }
		var r exclusionRule
		if expr, ok := strings.CutPrefix(p, "regex:"); ok {
			if expr == "" {
				return nil, invalid("empty regular expression")
			}
			re, err := regexp.Compile(expr)
			if err != nil {
				return nil, invalid(err.Error())
			}
			r.regex = re
		} else {
			if !fs.ValidPath(p) || p == "." || strings.ContainsAny(p, "\\\x00") {
				return nil, invalid("expected a relative glob")
			}
			parts := strings.Split(p, "/")
			for _, part := range parts {
				if strings.Contains(part, "**") && part != "**" {
					return nil, invalid("** must occupy a whole path segment")
				}
				if _, err := path.Match(part, ""); err != nil {
					return nil, invalid(err.Error())
				}
			}
			if len(parts) == 1 {
				r.name = p
			} else {
				r.segments = parts
			}
		}
		rules = append(rules, r)
	}
	return rules, nil
}

func (x Exclusions) compile() (exclusionRules, error) {
	var r exclusionRules
	var err error
	if r.files, err = compileRules("exclude_files", x.ExcludeFiles); err != nil {
		return r, err
	}
	r.dirs, err = compileRules("exclude_dirs", x.ExcludeDirs)
	return r, err
}

// A ** segment consumes zero or more path components. Retry at the most
// recent ** on a mismatch, without recursive backtracking.
func matchSegments(pattern, parts []string) bool {
	pi, si, star, retry := 0, 0, -1, 0
	for si < len(parts) {
		if pi < len(pattern) {
			if pattern[pi] == "**" {
				star, retry = pi, si
				pi++
				continue
			}
			if ok, _ := path.Match(pattern[pi], parts[si]); ok {
				pi++
				si++
				continue
			}
		}
		if star < 0 {
			return false
		}
		retry++
		pi, si = star+1, retry
	}
	for pi < len(pattern) && pattern[pi] == "**" {
		pi++
	}
	return pi == len(pattern)
}

func matches(rules []exclusionRule, name string) bool {
	var parts []string
	for _, r := range rules {
		switch {
		case r.regex != nil:
			if r.regex.MatchString(name) {
				return true
			}
		case r.name != "":
			if ok, _ := path.Match(r.name, path.Base(name)); ok {
				return true
			}
		default:
			if parts == nil {
				parts = strings.Split(name, "/")
			}
			if matchSegments(r.segments, parts) {
				return true
			}
		}
	}
	return false
}

// Test parents as well, so excluding a directory never looks like a mass deletion.
func (x exclusionRules) excluded(name string, dir bool) bool {
	if !dir {
		if matches(x.files, name) {
			return true
		}
		name = path.Dir(name)
	}
	for name != "." && name != "/" {
		if matches(x.dirs, name) {
			return true
		}
		name = path.Dir(name)
	}
	return false
}
