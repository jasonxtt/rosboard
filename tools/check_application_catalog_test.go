package main

import (
	"strings"
	"testing"
	"testing/fstest"

	"rosboard/internal/applicationpreset"
)

func TestCheckCatalogReportsUnusableLists(t *testing.T) {
	meta := fstest.MapFS{
		"site/good.yaml":  {Data: []byte("payload:\n  - DOMAIN-SUFFIX,good.example\n")},
		"ip/good.yaml":    {Data: []byte("payload:\n  - IP-CIDR,192.0.2.0/24\n")},
		"site/empty.yaml": {Data: []byte("payload:\n  - DOMAIN-REGEX,^x$\n")},
	}
	problems := checkCatalog(meta, []applicationpreset.ApplicationPreset{
		{ID: "good", RulePath: "site/good.yaml", IPPath: "ip/good.yaml"},
		{ID: "empty", RulePath: "site/empty.yaml"},
		{ID: "renamed", RulePath: "site/gone.yaml"},
		{ID: "wrong-ip", RulePath: "site/good.yaml", IPPath: "site/good.yaml"},
	})
	if len(problems) != 3 || !strings.HasPrefix(problems[0], "empty:") || !strings.HasPrefix(problems[1], "renamed:") || !strings.HasPrefix(problems[2], "wrong-ip:") {
		t.Fatalf("problems=%q", problems)
	}
}
