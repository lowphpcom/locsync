package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExclusionRules(t *testing.T) {
	var x Exclusions
	err := json.Unmarshal([]byte(`{
 "exclude_files":["*.log","site/**/part-?.tmp","regex:(?i)(^|/)backup-[0-9]+\\.sql$"],
 "exclude_dirs":[".git","*/runtime","regex:^default/(tmp|cache)$"]
 }`), &x)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := x.compile()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		dir, want bool
	}{
		{"api/error.log", false, true}, {"error.log", true, false},
		{"site/part-1.tmp", false, true}, {"site/a/b/part-x.tmp", false, true},
		{"site/a/part-12.tmp", false, false}, {"other/part-x.tmp", false, false},
		{"BACKUP-87.SQL", false, true}, {"db/backup-2.sql", false, true},
		{"db/not-backup-2.sql", false, false}, {"db/backup-2.sql.bak", false, false},
		{"app/.git/config", false, true}, {"api/runtime/mod/cache", true, true},
		{"default/tmp", true, true}, {"default/tmp", false, false},
		{"default/cache/nested/file", false, true}, {"site/default/cache", true, false},
	} {
		if got := rules.excluded(c.name, c.dir); got != c.want {
			t.Errorf("%q dir=%v: got %v", c.name, c.dir, got)
		}
	}
}
func TestInvalidExclusions(t *testing.T) {
	for _, p := range []string{"regex:", "regex:(", "a**b", "../x", "[", "/tmp"} {
		_, err := (Exclusions{ExcludeDirs: []string{p}}).compile()
		if err == nil || !strings.Contains(err.Error(), "exclude_dirs[0]") {
			t.Errorf("pattern %q: %v", p, err)
		}
	}
}
