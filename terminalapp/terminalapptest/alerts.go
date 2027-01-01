package terminalapptest

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

// SameAlerts holds the table of the monitoring page to the shipped rules: whoever reads of an
// alert has it, and whoever is alerted can read of it.
func SameAlerts(t *testing.T, rules, page string) {
	t.Helper()
	names := func(file, line string) (all []string) {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(line).FindAllStringSubmatch(string(text), -1) {
			all = append(all, m[1])
		}
		slices.Sort(all)
		return all
	}
	shipped, told := names(rules, `(?m)^\s+- alert: (\w+)$`), names(page, "(?m)^\\| `([A-Z]\\w+)` \\|.*\\| (?:info|warning|critical) \\|$")
	if len(shipped) == 0 || !slices.Equal(shipped, told) {
		t.Errorf("the rules have the alerts %v, and the page names %v", shipped, told)
	}
}
