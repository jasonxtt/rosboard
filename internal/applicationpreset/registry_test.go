package applicationpreset

import (
	"strings"
	"testing"
)

func TestDefaultRegistryCoversTheCatalog(t *testing.T) {
	registry := Default()
	presets := registry.List()
	if len(presets) < 400 {
		t.Fatalf("default registry size=%d, want the full catalog", len(presets))
	}
	for i, preset := range presets {
		if i > 0 && presets[i-1].ID >= preset.ID {
			t.Fatalf("default presets are not sorted and unique: %#v", presets)
		}
		for _, kind := range []string{"domain", "ip"} {
			if _, ok := CDNRuleURL(preset.URLForKind(kind)); !ok {
				t.Fatalf("preset %s has no trusted %s source: %#v", preset.ID, kind, preset)
			}
		}
	}
	openAI, ok := registry.Get("openai")
	if !ok || !containsFold(openAI.Aliases, "ChatGPT") {
		t.Fatalf("OpenAI preset is missing the ChatGPT search alias: %#v", openAI)
	}
}

func TestDefaultRegistryChoosesSourcePerKind(t *testing.T) {
	const meta = "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/"
	for _, test := range []struct{ id, domain, ip string }{
		{"claude", meta + "geosite/classical/anthropic.yaml", meta + "geosite/classical/anthropic.yaml"},
		{"telegram", meta + "geosite/classical/telegram.yaml", meta + "geoip/classical/telegram.yaml"},
		{"google", meta + "geosite/classical/google.yaml", meta + "geoip/classical/google.yaml"},
		{"steamcn", meta + "geosite/classical/steam@cn.yaml", meta + "geosite/classical/steam@cn.yaml"},
	} {
		preset, ok := Default().Get(test.id)
		if !ok || preset.URLForKind("domain") != test.domain || preset.URLForKind("ip") != test.ip {
			t.Errorf("%s: unexpected sources %#v", test.id, preset)
		}
	}
}

func TestCDNRuleURLRequiresTrustedRepositoryFile(t *testing.T) {
	for ruleURL, want := range map[string]string{
		"https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/YouTube/YouTube.yaml":           "",
		"https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/classical/category-scholar-!cn.yaml": "https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@meta/geo/geosite/classical/category-scholar-!cn.yaml",
		"https://example.test/rule/Clash/YouTube/YouTube.yaml":                                                            "",
		"https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/../secret.yaml":                              "",
		"https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/youtube.mrs":                         "",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@meta/geo/geosite/classical/youtube.yaml":                    "",
	} {
		if got, ok := CDNRuleURL(ruleURL); got != want || ok != (want != "") {
			t.Errorf("CDNRuleURL(%q)=%q, %t; want %q", ruleURL, got, ok, want)
		}
	}
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(value, want) {
			return true
		}
	}
	return false
}
