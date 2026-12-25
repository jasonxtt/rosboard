// Command generate_application_catalog creates the checked-in application
// preset manifest from local checkouts of the two upstream rule repositories:
//
//	git clone --depth 1 -b meta https://github.com/MetaCubeX/meta-rules-dat.git
//	git clone --depth 1 https://github.com/blackmatrix7/ios_rule_script.git
//	go run ./tools -meta <meta-rules-dat> -bm7 <ios_rule_script>
//
// Blackmatrix7 defines the preset list, so preset IDs stay stable for rules
// that already reference them. MetaCubeX supplies the content wherever it has
// an equivalent list. rosboard embeds the resulting manifest and never crawls
// GitHub while serving the UI.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"rosboard/internal/policy"
)

const (
	defaultOutput = "internal/applicationpreset/catalog.json"

	bm7Directory      = "rule/Clash/"
	metaSiteDirectory = "geo/geosite/classical/"
	metaIPDirectory   = "geo/geoip/classical/"
)

type catalogEntry struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Category string   `json:"category"`
	Aliases  []string `json:"aliases,omitempty"`
	// RulePath is the domain list, and the IP list too unless IPPath is set.
	RulePath string `json:"rulePath"`
	IPPath   string `json:"ipPath,omitempty"`
	// Incomplete marks presets whose full upstream list exceeds the source
	// limits, leaving only the partial base file.
	Incomplete bool `json:"incomplete,omitempty"`
}

// metaNameByID maps presets to a MetaCubeX geosite list with another name.
// An empty value keeps Blackmatrix7: the lists share a name but not a subject,
// such as abc (Agricultural Bank of China there, the US broadcaster here).
var metaNameByID = map[string]string{
	"abc":              "",
	"abematv":          "abema",
	"advertising":      "category-ads-all",
	"advertisinglite":  "category-ads-all",
	"amazonprimevideo": "primevideo",
	"appledev":         "apple-dev",
	"appletv":          "apple-tvplus",
	"bardai":           "google-gemini",
	"battle":           "blizzard",
	"bilibiliintl":     "biliintl",
	"claude":           "anthropic",
	"cryptocurrency":   "category-cryptocurrency",
	"ehgallery":        "ehentai",
	"epic":             "epicgames",
	"game":             "category-games",
	"gaode":            "amap",
	"gemini":           "google-gemini",
	"globalscholar":    "category-scholar-!cn",
	"huluusa":          "hulu",
	"jingdong":         "jd",
	"nivodtv":          "mudvod",
	"pchometw":         "pchome",
	"scholar":          "category-scholar-!cn",
	"shijichaoxing":    "chaoxing",
	"ubi":              "ubisoft",
	"wikipedia":        "wikimedia",
	"xiecheng":         "ctrip",
}

// metaDespiteCoverage lists presets whose larger Blackmatrix7 list is mostly
// throwaway CDN and tracker hostnames rather than missing coverage.
var metaDespiteCoverage = map[string]bool{"bilibili": true, "kuaishou": true, "lastfm": true}

// metaIPNames are the application lists in MetaCubeX geoip; the rest are
// countries. google is left out because it covers every Google Cloud customer.
var metaIPNames = map[string]bool{"cloudflare": true, "cloudfront": true, "facebook": true, "fastly": true, "netflix": true, "telegram": true, "twitter": true}

var categoryByID = map[string]string{
	"115":               "服务",
	"12306":             "服务",
	"1337x":             "下载",
	"360":               "服务",
	"AdGuardSDNSFilter": "广告与隐私",
	"Advertising":       "广告与隐私",
	"AdvertisingLite":   "广告与隐私",
	"Alibaba":           "开发与服务",
	"AliPay":            "支付",
	"Amazon":            "购物与服务",
	"Apple":             "系统服务",
	"Anthropic":         "AI",
	"Baidu":             "系统服务",
	"Bilibili":          "视频",
	"ChatGPT":           "AI",
	"Claude":            "AI",
	"Discord":           "即时通讯",
	"Docker":            "开发与服务",
	"Facebook":          "社交",
	"Google":            "系统服务",
	"Instagram":         "社交",
	"Microsoft":         "系统服务",
	"Netflix":           "视频",
	"OpenAI":            "AI",
	"Reddit":            "社交",
	"Shopify":           "购物与服务",
	"Slack":             "即时通讯",
	"Spotify":           "音乐",
	"Telegram":          "即时通讯",
	"TikTok":            "社交",
	"Twitch":            "视频",
	"Twitter":           "社交",
	"WhatsApp":          "即时通讯",
	"YouTube":           "视频",
}

var displayNameByID = map[string]string{
	"Twitter": "X / Twitter",
}

var aliasesByID = map[string][]string{
	"Bilibili": {"哔哩哔哩", "B站"},
	"ChatGPT":  {"OpenAI ChatGPT", "GPT"},
	"OpenAI":   {"ChatGPT", "GPT", "OpenAI ChatGPT"},
	"TikTok":   {"抖音国际版"},
	"Telegram": {"TG"},
	"Twitter":  {"X", "推特"},
	"YouTube":  {"Google Video", "油管"},
}

func main() {
	metaRoot := flag.String("meta", "", "meta-rules-dat checkout (meta branch)")
	bm7Root := flag.String("bm7", "", "ios_rule_script checkout")
	output := flag.String("output", defaultOutput, "catalog output path")
	flag.Parse()
	if *metaRoot == "" || *bm7Root == "" {
		fail(errors.New("both -meta and -bm7 checkouts are required"))
	}

	entries, err := buildCatalog(os.DirFS(*metaRoot), os.DirFS(*bm7Root))
	if err != nil {
		fail(err)
	}
	encoded, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		fail(err)
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(*output, encoded, 0o644); err != nil {
		fail(err)
	}
	fmt.Printf("wrote %d application presets to %s\n", len(entries), filepath.Clean(*output))
}

func buildCatalog(meta, bm7 fs.FS) ([]catalogEntry, error) {
	files, err := fs.Glob(bm7, bm7Directory+"*/*.yaml")
	if err != nil {
		return nil, err
	}
	filesByDirectory := make(map[string][]string)
	for _, file := range files {
		relative := strings.TrimPrefix(file, bm7Directory)
		directory := path.Dir(relative)
		filesByDirectory[directory] = append(filesByDirectory[directory], relative)
	}
	if len(filesByDirectory) == 0 {
		return nil, fmt.Errorf("checkout contains no rule/Clash YAML files")
	}

	directories := make([]string, 0, len(filesByDirectory))
	for directory := range filesByDirectory {
		directories = append(directories, directory)
	}
	sort.Strings(directories)
	entries := make([]catalogEntry, 0, len(directories))
	usedIDs := make(map[string]int, len(directories))
	for _, directory := range directories {
		files := filesByDirectory[directory]
		sort.Strings(files)
		name := displayNameByID[directory]
		if name == "" {
			name = directory
		}
		category := categoryByID[directory]
		if category == "" {
			category = "其他"
		}
		id := stableID(directory)
		usedIDs[id]++
		if usedIDs[id] > 1 {
			id = fmt.Sprintf("%s-%d", id, usedIDs[id])
		}
		entry := catalogEntry{ID: id, Name: name, Category: category, Aliases: aliasesByID[directory]}
		if err := chooseSources(&entry, meta, bm7, directory, files); err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// chooseSources picks the rule files for one preset by content.
func chooseSources(entry *catalogEntry, meta, bm7 fs.FS, directory string, files []string) error {
	bm7Path := bm7Directory + chooseRulePath(directory, files)
	bm7Domains, bm7IPs, err := loadRules(bm7, bm7Path)
	if err != nil {
		return err
	}
	// Very large Blackmatrix7 lists leave most domains out of the base file and
	// ship them as _Domain; only _Classical has the whole list in a form the
	// source parser reads.
	incomplete := false
	base := strings.TrimSuffix(bm7Path, ".yaml")
	if _, err := fs.Stat(bm7, base+"_Domain.yaml"); err == nil {
		domains, ips, err := loadRules(bm7, base+"_Classical.yaml")
		if err != nil {
			return err
		}
		if len(domains) > len(bm7Domains) {
			bm7Path, bm7Domains, bm7IPs = base+"_Classical.yaml", domains, ips
		} else {
			incomplete = true
		}
	}

	metaPath, err := chooseMetaPath(entry.ID, meta, bm7Domains)
	if err != nil {
		return err
	}
	entry.RulePath = bm7Path
	if metaPath != "" {
		entry.RulePath = metaPath
		if len(bm7IPs) > 0 {
			entry.IPPath = bm7Path
		}
	} else {
		entry.Incomplete = incomplete
	}
	if metaIPNames[entry.ID] {
		if _, ips, err := loadRules(meta, metaIPDirectory+entry.ID+".yaml"); err != nil {
			return err
		} else if len(ips) > 0 {
			entry.IPPath = metaIPDirectory + entry.ID + ".yaml"
		}
	}
	return nil
}

// chooseMetaPath returns the MetaCubeX domain list for a preset, or "" to keep
// Blackmatrix7. A same-named list that is at most half the size and misses
// most of the Blackmatrix7 domains would lose coverage, so it is not used.
func chooseMetaPath(id string, meta fs.FS, bm7Domains []policy.ParsedRule) (string, error) {
	name, mapped := metaNameByID[id]
	if !mapped {
		name = id
	}
	if name == "" {
		return "", nil
	}
	metaPath := metaSiteDirectory + name + ".yaml"
	domains, _, err := loadRules(meta, metaPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !mapped {
			return "", nil
		}
		return "", err
	}
	if len(domains) == 0 {
		return "", nil
	}
	if !mapped && !metaDespiteCoverage[id] && len(domains)*2 <= len(bm7Domains) && coveredRules(bm7Domains, domains)*2 < len(bm7Domains) {
		return "", nil
	}
	return metaPath, nil
}

// coveredRules counts the rules whose domain is matched by the candidate list.
func coveredRules(rules, candidate []policy.ParsedRule) int {
	exact, suffixes := make(map[string]bool), make(map[string]bool)
	for _, rule := range candidate {
		switch rule.Type {
		case policy.RuleTypeExact:
			exact[rule.Domain] = true
		case policy.RuleTypeSuffix:
			suffixes[rule.Domain] = true
		}
	}
	count := 0
	for _, rule := range rules {
		matched := exact[rule.Domain]
		for domain, more := rule.Domain, true; !matched && more; _, domain, more = strings.Cut(domain, ".") {
			matched = suffixes[domain]
		}
		if matched {
			count++
		}
	}
	return count
}

// loadRules reads one file with the parser rosboard uses at runtime, so a list
// rosboard would reject (too large, or in another format) counts as empty.
func loadRules(root fs.FS, name string) (domains, ips []policy.ParsedRule, err error) {
	body, err := fs.ReadFile(root, name)
	if err != nil {
		return nil, nil, err
	}
	if parsed, err := policy.ParseClashYAML(body); err == nil {
		domains = parsed.Rules
	}
	if parsed, err := policy.ParseClashYAMLIP(body); err == nil {
		ips = parsed.Rules
	}
	return domains, ips, nil
}

func stableID(value string) string {
	var result strings.Builder
	separator := false
	for _, character := range strings.ToLower(strings.TrimSpace(value)) {
		if unicode.IsLetter(character) || unicode.IsDigit(character) {
			result.WriteRune(character)
			separator = false
		} else if result.Len() > 0 && !separator {
			result.WriteByte('-')
			separator = true
		}
	}
	return strings.Trim(result.String(), "-")
}

func chooseRulePath(directory string, files []string) string {
	preferred := []string{
		directory + "/" + directory + ".yaml",
		directory + "/" + directory + "_Domain.yaml",
		directory + "/" + directory + "_IP.yaml",
		directory + "/" + directory + "_Classical.yaml",
	}
	for _, candidate := range preferred {
		for _, file := range files {
			if file == candidate {
				return file
			}
		}
	}
	for _, file := range files {
		if !strings.HasSuffix(file, "_No_Resolve.yaml") {
			return file
		}
	}
	return files[0]
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
