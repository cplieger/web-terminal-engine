package terminalapptest

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/health/v2"
)

// noRule are the codes of every terminal that ring nowhere, each with the reason.
var noRule = map[string]string{
	"backup_old_stay":            "the page says it, and the store rings before its disk is full",
	"host_list_refused":          "the other names of the app go on",
	"host_setting_refused":       "the other names of the app go on",
	"second_factor_off":          "an owner chose it, and its use from the internet rings",
	"store_log_long":             "it is over when the disk is less busy, and a save that fails rings",
	"tls_candidate_root_invalid": "the certificate of now goes on",
	"tls_leaf_file_unwritten":    "the app goes on with the certificate in its memory",
}

// CheckAlerts holds the shipped rules in dir to all that can be wrong with an app, and the table
// of its monitoring page to the rules: whoever reads of an alert has it, and whoever is alerted
// can read of it. id is the app's Config.ID, and quiet has the app's own codes that ring nowhere.
func CheckAlerts(t *testing.T, dir, page, id string, codes health.Codes, quiet map[string]string) {
	t.Helper()
	all := maps.Clone(noRule)
	maps.Copy(all, quiet)
	alertrules.CheckCodes(t, dir, id+"_condition", codes, all)
	names := func(file, line string) (found []string) {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(line).FindAllStringSubmatch(string(text), -1) {
			found = append(found, m[1])
		}
		slices.Sort(found)
		return found
	}
	shipped := names(filepath.Join(dir, "promql.yaml"), `(?m)^\s+- alert: (\w+)$`)
	told := names(page, "(?m)^\\| `([A-Z]\\w+)` \\|.*\\| (?:info|warning|critical) \\|$")
	if len(shipped) == 0 || !slices.Equal(shipped, told) {
		t.Errorf("the rules have the alerts %v, and the page names %v", shipped, told)
	}
}
