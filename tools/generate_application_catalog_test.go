package main

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"rosboard/internal/policy"
)

func rulesFile(rules ...string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("payload:\n  - " + strings.Join(rules, "\n  - ") + "\n")}
}

func numberedDomains(prefix string, count int) []string {
	rules := make([]string, count)
	for index := range rules {
		rules[index] = fmt.Sprintf("DOMAIN-SUFFIX,%s%d.example", prefix, index)
	}
	return rules
}

func TestBuildCatalogPrefersMetaCubeX(t *testing.T) {
	meta := fstest.MapFS{
		metaSiteDirectory + "youtube.yaml":          rulesFile("DOMAIN-SUFFIX,youtube.com"),
		metaSiteDirectory + "anthropic.yaml":        rulesFile("DOMAIN-SUFFIX,claude.com"),
		metaSiteDirectory + "abc.yaml":              rulesFile("DOMAIN-SUFFIX,abcnews.com"),
		metaSiteDirectory + "ubuntu.yaml":           rulesFile("DOMAIN-SUFFIX,ubuntu.com"),
		metaSiteDirectory + "telegram.yaml":         rulesFile("DOMAIN-SUFFIX,t.me"),
		metaIPDirectory + "telegram.yaml":           rulesFile("IP-CIDR,91.108.4.0/22"),
		metaSiteDirectory + "google.yaml":           rulesFile("DOMAIN-SUFFIX,google.com"),
		metaIPDirectory + "google.yaml":             rulesFile("IP-CIDR,34.0.0.0/15"),
		metaSiteDirectory + "category-ads-all.yaml": rulesFile("DOMAIN-SUFFIX,ads.example"),
	}
	tooMany := numberedDomains("max", policy.MaxSourceRules+1)
	bm7 := fstest.MapFS{
		"rule/Clash/ignore.txt":                             {Data: []byte("ignored")},
		"rule/Clash/YouTube/YouTube.yaml":                   rulesFile("DOMAIN-SUFFIX,youtube.com", "IP-CIDR,172.110.32.0/21"),
		"rule/Clash/Claude/Claude.yaml":                     rulesFile("DOMAIN-SUFFIX,claude.ai"),
		"rule/Clash/ABC/ABC.yaml":                           rulesFile("DOMAIN-SUFFIX,abchina.com"),
		"rule/Clash/Ubuntu/Ubuntu.yaml":                     rulesFile(append(numberedDomains("ubuntu", 5), "DOMAIN-SUFFIX,ubuntu.com")...),
		"rule/Clash/OnlyBm7/OnlyBm7.yaml":                   rulesFile("DOMAIN-SUFFIX,only.example"),
		"rule/Clash/Telegram/Telegram.yaml":                 rulesFile("DOMAIN-SUFFIX,t.me", "IP-CIDR,91.108.4.0/22"),
		"rule/Clash/Google/Google.yaml":                     rulesFile("DOMAIN-SUFFIX,google.com", "IP-CIDR,142.250.0.0/15"),
		"rule/Clash/Some App/Some App_Domain.yaml":          rulesFile("DOMAIN,app.example"),
		"rule/Clash/Some App/Some App_No_Resolve.yaml":      rulesFile("DOMAIN,app.example"),
		"rule/Clash/Split/Split.yaml":                       rulesFile("DOMAIN-KEYWORD,split"),
		"rule/Clash/Split/Split_Domain.yaml":                rulesFile("'.split.example'"),
		"rule/Clash/Split/Split_Classical.yaml":             rulesFile("DOMAIN-KEYWORD,split", "DOMAIN-SUFFIX,split.example"),
		"rule/Clash/Huge/Huge.yaml":                         rulesFile("DOMAIN-KEYWORD,huge"),
		"rule/Clash/Huge/Huge_Domain.yaml":                  rulesFile("'.huge.example'"),
		"rule/Clash/Huge/Huge_Classical.yaml":               rulesFile(tooMany...),
		"rule/Clash/Advertising/Advertising.yaml":           rulesFile("IP-CIDR,203.0.113.0/24"),
		"rule/Clash/Advertising/Advertising_Domain.yaml":    rulesFile("'.ads.example'"),
		"rule/Clash/Advertising/Advertising_Classical.yaml": rulesFile(tooMany...),
	}
	entries, err := buildCatalog(meta, bm7)
	if err != nil {
		t.Fatal(err)
	}
	type sources struct {
		rule, ip   string
		incomplete bool
	}
	want := map[string]sources{
		"youtube":     {rule: metaSiteDirectory + "youtube.yaml", ip: "rule/Clash/YouTube/YouTube.yaml"},
		"claude":      {rule: metaSiteDirectory + "anthropic.yaml"},
		"abc":         {rule: metaSiteDirectory + "abc.yaml"},
		"ubuntu":      {rule: metaSiteDirectory + "ubuntu.yaml"},
		"onlybm7":     {rule: "rule/Clash/OnlyBm7/OnlyBm7.yaml"},
		"telegram":    {rule: metaSiteDirectory + "telegram.yaml", ip: metaIPDirectory + "telegram.yaml"},
		"google":      {rule: metaSiteDirectory + "google.yaml", ip: metaIPDirectory + "google.yaml"},
		"some-app":    {rule: "rule/Clash/Some App/Some App_Domain.yaml"},
		"split":       {rule: "rule/Clash/Split/Split_Classical.yaml"},
		"huge":        {rule: "rule/Clash/Huge/Huge.yaml", incomplete: true},
		"advertising": {rule: metaSiteDirectory + "category-ads-all.yaml", ip: "rule/Clash/Advertising/Advertising.yaml"},
	}
	if len(entries) != len(want) {
		t.Fatalf("catalog entries=%#v, want %d", entries, len(want))
	}
	for _, entry := range entries {
		if got := (sources{entry.RulePath, entry.IPPath, entry.Incomplete}); got != want[entry.ID] {
			t.Errorf("%s sources=%#v, want %#v", entry.ID, got, want[entry.ID])
		}
	}
}

func TestBuildCatalogRejectsBrokenMetaMapping(t *testing.T) {
	bm7 := fstest.MapFS{"rule/Clash/Claude/Claude.yaml": rulesFile("DOMAIN-SUFFIX,claude.ai")}
	if _, err := buildCatalog(fstest.MapFS{}, bm7); err == nil {
		t.Fatal("a mapped MetaCubeX list that no longer exists must fail generation")
	}
}

func TestChooseRulePathKeepsSingleBaseForACompleteVariantFamily(t *testing.T) {
	directory := "Example"
	files := []string{
		directory + "/" + directory + "_Classical.yaml",
		directory + "/" + directory + "_Domain.yaml",
		directory + "/" + directory + "_IP.yaml",
		directory + "/" + directory + ".yaml",
	}
	if got := chooseRulePath(directory, files); got != directory+"/"+directory+".yaml" {
		t.Fatalf("variant family path=%q, want the base YAML", got)
	}
}
