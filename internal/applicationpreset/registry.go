// Package applicationpreset contains the source-controlled application
// catalog used by the canonical policy model. Presets are metadata; selected
// rules are fetched lazily and materialized as ordinary hidden TargetLists.
package applicationpreset

import (
	_ "embed"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// ruleRepository is an upstream repository built-in presets may read from. Its
// path prefix identifies it in the catalog.
type ruleRepository struct {
	prefix  string
	rawBase string
	cdnBase string
}

var ruleRepositories = []ruleRepository{
	{
		prefix:  "geo/",
		rawBase: "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/",
		cdnBase: "https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@meta/",
	},
	{
		prefix:  "rule/Clash/",
		rawBase: "https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/",
		cdnBase: "https://cdn.jsdelivr.net/gh/blackmatrix7/ios_rule_script@master/",
	},
}

// catalogJSON is generated from the MetaCubeX and Blackmatrix7 rule trees by
// tools/generate_application_catalog.go. Keeping relative paths in the
// catalog makes the runtime independent of the GitHub API and lets the
// selector fetch only the YAML chosen by the user.
//
//go:embed catalog.json
var catalogJSON []byte

var defaultRegistry = loadDefaultRegistry()

type ApplicationPreset struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Category string   `json:"category,omitempty"`
	Aliases  []string `json:"aliases,omitempty"`
	RulePath string   `json:"rulePath,omitempty"`
	// RuleURL holds the domain rules, and the IP rules too unless IPURL is set.
	RuleURL string `json:"ruleURL"`
	IPPath  string `json:"ipPath,omitempty"`
	IPURL   string `json:"ipURL,omitempty"`
	// Incomplete marks lists too large to import in full.
	Incomplete bool `json:"incomplete,omitempty"`
}

// URLForKind returns the upstream file a preset's domain or IP list comes from.
func (preset ApplicationPreset) URLForKind(kind string) string {
	if kind == "ip" && preset.IPURL != "" {
		return preset.IPURL
	}
	return preset.RuleURL
}

// CDNRuleURL returns the only supported transport fallback for a built-in
// preset file. The GitHub URL remains canonical; callers must use the returned
// URL only for a retry, never as provenance.
func CDNRuleURL(ruleURL string) (string, bool) {
	for _, repository := range ruleRepositories {
		rulePath, ok := strings.CutPrefix(ruleURL, repository.rawBase)
		if ok && trustedRulePath(rulePath, repository.prefix) {
			return repository.cdnBase + rulePath, true
		}
	}
	return "", false
}

func trustedRulePath(rulePath, prefix string) bool {
	if !strings.HasPrefix(rulePath, prefix) || !strings.HasSuffix(rulePath, ".yaml") {
		return false
	}
	for _, segment := range strings.Split(rulePath, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded != segment || segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, `\\?#`) {
			return false
		}
	}
	return true
}

type Registry struct {
	presets []ApplicationPreset
}

func Default() *Registry {
	return defaultRegistry
}

func loadDefaultRegistry() *Registry {
	var presets []ApplicationPreset
	if err := json.Unmarshal(catalogJSON, &presets); err != nil {
		panic("application preset catalog is invalid: " + err.Error())
	}
	return New(presets)
}

func New(presets []ApplicationPreset) *Registry {
	result := &Registry{presets: make([]ApplicationPreset, 0, len(presets))}
	seen := make(map[string]bool, len(presets))
	for _, preset := range presets {
		preset.ID = strings.TrimSpace(preset.ID)
		preset.Name = strings.TrimSpace(preset.Name)
		preset.Category = strings.TrimSpace(preset.Category)
		preset.RulePath = strings.TrimSpace(preset.RulePath)
		preset.RuleURL = strings.TrimSpace(preset.RuleURL)
		if preset.ID == "" || seen[preset.ID] {
			continue
		}
		if preset.Name == "" {
			preset.Name = preset.ID
		}
		if preset.Category == "" {
			preset.Category = "其他"
		}
		if preset.RuleURL == "" && preset.RulePath != "" {
			preset.RuleURL = rawRuleURL(preset.RulePath)
		}
		if preset.IPURL == "" && preset.IPPath != "" {
			preset.IPURL = rawRuleURL(preset.IPPath)
		}
		preset.Aliases = normalizeAliases(preset.Aliases, preset.Name, preset.ID)
		seen[preset.ID] = true
		result.presets = append(result.presets, preset)
	}
	sort.Slice(result.presets, func(i, j int) bool { return result.presets[i].ID < result.presets[j].ID })
	return result
}

func rawRuleURL(rulePath string) string {
	for _, repository := range ruleRepositories {
		if strings.HasPrefix(rulePath, repository.prefix) {
			return repository.rawBase + rulePath
		}
	}
	return ""
}

func normalizeAliases(values []string, name, id string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values)+2)
	for _, value := range append(append([]string{}, values...), name, id) {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, value)
	}
	sort.Slice(result, func(i, j int) bool { return strings.ToLower(result[i]) < strings.ToLower(result[j]) })
	return result
}

func (r *Registry) List() []ApplicationPreset {
	if r == nil {
		return []ApplicationPreset{}
	}
	return append([]ApplicationPreset(nil), r.presets...)
}

func (r *Registry) Get(id string) (ApplicationPreset, bool) {
	id = strings.TrimSpace(id)
	for _, preset := range r.List() {
		if preset.ID == id {
			return preset, true
		}
	}
	return ApplicationPreset{}, false
}
