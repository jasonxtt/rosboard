// Command check_application_catalog verifies the application preset catalog
// against a local checkout of the upstream rules:
//
//	git clone --depth 1 -b meta https://github.com/MetaCubeX/meta-rules-dat.git
//	go run ./tools -meta <meta-rules-dat>
//
// The catalog is maintained by hand. The check reads every referenced file with
// the parser rosboard uses at runtime, so a list that was renamed upstream or
// that rosboard would reject is reported.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"

	"rosboard/internal/applicationpreset"
	"rosboard/internal/policy"
)

func main() {
	metaRoot := flag.String("meta", "", "meta-rules-dat checkout (meta branch)")
	flag.Parse()
	if *metaRoot == "" {
		fmt.Fprintln(os.Stderr, "a -meta checkout is required")
		os.Exit(2)
	}
	presets := applicationpreset.Default().List()
	problems := checkCatalog(os.DirFS(*metaRoot), presets)
	for _, problem := range problems {
		fmt.Fprintln(os.Stderr, problem)
	}
	if len(problems) > 0 {
		os.Exit(1)
	}
	fmt.Printf("checked %d application presets\n", len(presets))
}

func checkCatalog(meta fs.FS, presets []applicationpreset.ApplicationPreset) []string {
	var problems []string
	check := func(id, name, kind string) {
		body, err := fs.ReadFile(meta, name)
		if err == nil {
			var parsed policy.PreparedSourceContent
			if parsed, err = policy.PrepareSourceContent(body, kind); err == nil && len(parsed.Rules) == 0 {
				err = fmt.Errorf("%s has no %s rules", name, kind)
			}
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", id, err))
		}
	}
	for _, preset := range presets {
		check(preset.ID, preset.RulePath, policy.KindDomain)
		if preset.IPPath != "" {
			check(preset.ID, preset.IPPath, policy.KindIP)
		}
	}
	return problems
}
