package terminalapptest

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/health/v2"
)

// quiet are the codes of every terminal that ring nowhere: the page says them, and nothing gets
// worse while nobody looks. second_factor_off is what an owner chose, and its use from the
// internet rings.
var quiet = []string{
	"backup_old_stay", "second_factor_off", "host_list_refused", "host_setting_refused", "store_log_long", "tls_candidate_root_invalid", "tls_leaf_file_unwritten",
}

// CheckAlerts holds the shipped rules to all that can be wrong with an app, and the table of its
// monitoring page to the rules. Each code has a rule or is named as one of the app that rings
// nowhere; whoever reads of an alert has it, and whoever is alerted can read of it.
func CheckAlerts(t *testing.T, rules, page string, codes health.Codes, quietHere ...string) {
	t.Helper()
	find := func(file, expression string) (all []string) {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(expression).FindAllStringSubmatch(string(text), -1) {
			all = append(all, m[1])
		}
		slices.Sort(all)
		return all
	}
	shipped, told := find(rules, `(?m)^\s+- alert: (\w+)$`), find(page, "(?m)^\\| `([A-Z]\\w+)` \\|.*\\| (?:info|warning|critical) \\|$")
	if len(shipped) == 0 || !slices.Equal(shipped, told) {
		t.Errorf("the rules have the alerts %v, and the page names %v", shipped, told)
	}
	rings := strings.Split(strings.Join(find(rules, `_condition\{code=~?"([^"]+)"\}`), "|"), "|")
	silent := slices.Concat(quiet, quietHere)
	for _, name := range codes.Names() {
		if slices.Contains(rings, name) == slices.Contains(silent, name) {
			t.Errorf("%s has to be in one rule, or among those that ring nowhere", name)
		}
	}
	for _, name := range slices.Concat(rings, silent) {
		if !slices.Contains(codes.Names(), name) {
			t.Errorf("a rule or the list of the silent ones names %s, which nothing says", name)
		}
	}
}
