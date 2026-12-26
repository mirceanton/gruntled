package terragrunt

import (
	"strings"
	"testing"
)

func TestCheckPlanArguments(t *testing.T) {
	for _, test := range []struct {
		name string
		// Extra arguments from the unit, TF_CLI_ARGS and TF_CLI_ARGS_plan.
		extra         []string
		all, planOnly string
		// What the error must mention if the plan isn't full.
		want string
	}{
		{name: "none"},
		{name: "harmless", extra: []string{"-parallelism=3", "-lock-timeout", "5m", "-var-file=a.tfvars", "-var", "target=-target=a"},
			all: "-no-color -compact-warnings", planOnly: `-var 'name=-refresh=false' -input=false`},
		{name: "defaults given", extra: []string{"-refresh=true", "-destroy=false", "-refresh-only=0"}},
		{name: "replace", extra: []string{"-replace=a.b"}},

		{name: "target", extra: []string{"-target=a.b"}, want: "-target"},
		{name: "target, two words", extra: []string{"-target", "a.b"}, want: "-target"},
		{name: "target, two dashes", extra: []string{"--target=a.b"}, want: "-target"},
		{name: "target-file", extra: []string{"-target-file=list"}, want: "-target-file"},
		{name: "exclude", extra: []string{"-exclude=a.b"}, want: "-exclude"},
		{name: "exclude-file", extra: []string{"-exclude-file=list"}, want: "-exclude-file"},
		{name: "no refresh", extra: []string{"-refresh=false"}, want: "-refresh=false"},
		{name: "no refresh, short", extra: []string{"-refresh=0"}, want: "-refresh=false"},
		{name: "refresh only", extra: []string{"-refresh-only"}, want: "-refresh-only"},
		{name: "destroy", extra: []string{"-destroy"}, want: "-destroy"},
		{name: "another state", extra: []string{"-state=other"}, want: "-state"},
		{name: "TF_CLI_ARGS", all: "-no-color -target=a.b", want: "-target"},
		{name: "TF_CLI_ARGS_plan", planOnly: `-parallelism=3 "-exclude" 'a.b'`, want: "-exclude"},
		{name: "after another flag", extra: []string{"-var", "a=b", "-target", "a.b"}, want: "-target"},
		// Which one wins depends on the order, so neither is trusted.
		{name: "refresh both ways", extra: []string{"-refresh=true"}, planOnly: "-refresh=false", want: "-refresh=false"},

		{name: "unrecognised flag", extra: []string{"-brand-new"}, want: "brand-new"},
		{name: "extra word", extra: []string{"word", "-target=a.b"}, want: "word"},
		{name: "unreadable variable", all: `-var "a`, want: "TF_CLI_ARGS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TF_CLI_ARGS", test.all)
			t.Setenv("TF_CLI_ARGS_plan", test.planOnly)
			// Terragrunt puts its own arguments last.
			file, err := checkPlanArguments(nil, append(test.extra, "-lock=false", "-input=false", "-out=/plans/a/tfplan.tfplan"))
			// Without the file, nobody would learn what is wrong with the plan.
			if file != "/plans/a/tfplan.tfplan" {
				t.Errorf("got file %q", file)
			}
			if test.want == "" {
				if err != nil {
					t.Errorf("got error %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got error %v, want one about %s", err, test.want)
			}
		})
	}
}
