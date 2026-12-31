package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"rosboard/internal/applicationpreset"
	"rosboard/internal/policy"
	"rosboard/internal/policyv2"
)

type applicationPresetPreview struct {
	DeviceID  string
	PresetID  string
	Domain    policy.PreparedSourceContent
	IP        policy.PreparedSourceContent
	ExpiresAt time.Time
}

func isApplicationPresetPath(path string) bool {
	return path == "/api/application-presets" || strings.HasPrefix(path, "/api/application-presets/")
}

func (s *Server) applicationPresets() *applicationpreset.Registry {
	if s.presetRegistry != nil {
		return s.presetRegistry
	}
	return applicationpreset.Default()
}

func (s *Server) serveApplicationPresetAPI(writer http.ResponseWriter, request *http.Request) {
	relative := strings.Trim(strings.TrimPrefix(request.URL.Path, "/api/application-presets"), "/")
	if relative == "" {
		if request.Method != http.MethodGet {
			writePolicyJson(writer, http.StatusMethodNotAllowed, map[string]any{"code": "method_not_allowed", "error": "不支持的请求方法"})
			return
		}
		writePolicyJson(writer, http.StatusOK, map[string]any{"presets": s.applicationPresets().List()})
		return
	}
	parts := strings.Split(relative, "/")
	if len(parts) != 2 || (parts[1] != "preview" && parts[1] != "target-lists") || request.Method != http.MethodPost {
		writePolicyJson(writer, http.StatusMethodNotAllowed, map[string]any{"code": "method_not_allowed", "error": "不支持的请求方法"})
		return
	}
	preset, ok := s.applicationPresets().Get(parts[0])
	if !ok {
		writePolicyJson(writer, http.StatusNotFound, map[string]any{"code": "preset_not_found", "error": "应用预设不存在"})
		return
	}
	device, ok := s.resolvePolicyDevice(writer, request)
	if !ok {
		return
	}
	if parts[1] == "preview" {
		s.previewApplicationPreset(writer, request, device, preset)
		return
	}
	if !s.requirePolicyWriteAccess(writer, request, device.device) {
		return
	}
	s.materializeApplicationPreset(writer, request, device, preset)
}

func (s *Server) previewApplicationPreset(writer http.ResponseWriter, request *http.Request, device policyDeviceContext, preset applicationpreset.ApplicationPreset) {
	fetcher := s.sourceFetcher
	if fetcher == nil {
		fetcher = policy.NewSourceFetcher(policy.FetcherOptions{})
	}
	domainBody, ipBody, err := fetchApplicationPresetRules(request.Context(), fetcher, preset)
	if err != nil {
		writePolicyJson(writer, http.StatusBadGateway, map[string]any{"code": "fetch_failed", "error": err.Error()})
		return
	}
	preview := applicationPresetPreview{DeviceID: device.device.ID, PresetID: preset.ID, ExpiresAt: time.Now().UTC().Add(policyPreviewLifetime)}
	preview.Domain, _ = policy.PrepareSourceContent(domainBody, policy.KindDomain)
	preview.IP, _ = policy.PrepareSourceContent(ipBody, policy.KindIP)
	if len(preview.Domain.Rules) == 0 && len(preview.IP.Rules) == 0 {
		writePolicyJson(writer, http.StatusUnprocessableEntity, map[string]any{"code": "preset_has_no_supported_rules", "error": "预设不包含可用的域名或 IP 规则"})
		return
	}
	previewID := s.saveApplicationPresetPreview(preview)
	existing := s.existingPresetTargetIDs(request, device, preset)
	writePolicyJson(writer, http.StatusOK, map[string]any{
		"previewId": previewID, "id": preset.ID, "name": preset.Name, "category": preset.Category, "aliases": preset.Aliases, "rulePath": preset.RulePath, "ruleURL": preset.RuleURL, "ipURL": preset.IPURL,
		"domain": preparedPresetSummary(preview.Domain, policy.KindDomain), "ip": preparedPresetSummary(preview.IP, policy.KindIP),
		"existingTargetListIds": existing,
	})
}

func preparedPresetSummary(content policy.PreparedSourceContent, kind string) map[string]any {
	rules := make([]map[string]string, 0, minPresetPreviewRules)
	for index, rule := range content.Rules {
		if index >= minPresetPreviewRules {
			break
		}
		key := "domain"
		if kind == policy.KindIP {
			key = "address"
		}
		rules = append(rules, map[string]string{"type": string(rule.Type), key: rule.Domain})
	}
	return map[string]any{"validRules": len(content.Rules), "counts": content.Counts(), "ignored": content.Ignored, "errorSamples": content.ErrorSamples, "rules": rules}
}

const minPresetPreviewRules = 100

const applicationPresetPrimaryTimeout = 6 * time.Second

// fetchApplicationPresetRules reads the preset's domain and IP files, which are
// often the same one.
func fetchApplicationPresetRules(ctx context.Context, fetcher *policy.SourceFetcher, preset applicationpreset.ApplicationPreset) (domainBody, ipBody []byte, err error) {
	domainURL, ipURL := preset.URLForKind(policy.KindDomain), preset.URLForKind(policy.KindIP)
	if domainURL == ipURL {
		fetched, err := fetchApplicationPresetRule(ctx, fetcher, domainURL)
		return fetched.Body, fetched.Body, err
	}
	var ipResult policy.FetchResult
	var ipErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		ipResult, ipErr = fetchApplicationPresetRule(ctx, fetcher, ipURL)
	}()
	domainResult, domainErr := fetchApplicationPresetRule(ctx, fetcher, domainURL)
	<-done
	if err := errors.Join(domainErr, ipErr); err != nil {
		return nil, nil, err
	}
	return domainResult.Body, ipResult.Body, nil
}

func fetchApplicationPresetRule(ctx context.Context, fetcher *policy.SourceFetcher, ruleURL string) (policy.FetchResult, error) {
	fallbackURL, canFallback := applicationpreset.CDNRuleURL(ruleURL)
	if !canFallback {
		return fetcher.Fetch(ctx, ruleURL, policy.FetchOptions{})
	}

	totalCtx, cancel := context.WithTimeout(ctx, policy.SourceFetchTimeout)
	defer cancel()
	primaryCtx, cancelPrimary := context.WithTimeout(totalCtx, applicationPresetPrimaryTimeout)
	primary, primaryErr := fetcher.Fetch(primaryCtx, ruleURL, policy.FetchOptions{})
	cancelPrimary()
	if primaryErr == nil {
		return primary, nil
	}
	if !policy.IsRetryableSourceError(primaryErr) {
		return policy.FetchResult{}, primaryErr
	}

	fallback, fallbackErr := fetcher.Fetch(totalCtx, fallbackURL, policy.FetchOptions{})
	if fallbackErr != nil {
		return policy.FetchResult{}, fmt.Errorf("应用预设来源不可用：%w", fallbackErr)
	}
	return fallback, nil
}

func (s *Server) materializeApplicationPreset(writer http.ResponseWriter, request *http.Request, device policyDeviceContext, preset applicationpreset.ApplicationPreset) {
	previewID := strings.TrimSpace(request.URL.Query().Get("previewId"))
	preview, ok := s.applicationPresetPreview(previewID, device.device.ID, preset.ID)
	if !ok {
		writePolicyJson(writer, http.StatusUnprocessableEntity, map[string]any{"code": "invalid_preset_preview", "error": "需要有效的预设预览"})
		return
	}
	var payload struct {
		RequestedKinds []string `json:"requestedKinds"`
	}
	if request.Body != nil {
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil && !errors.Is(err, io.EOF) {
			writePolicyJson(writer, http.StatusBadRequest, map[string]any{"code": "invalid_body", "error": err.Error()})
			return
		}
	}
	requestedKinds, err := applicationpreset.ResolveRequestedKinds(payload.RequestedKinds, len(preview.Domain.Rules) > 0, len(preview.IP.Rules) > 0)
	if err != nil {
		writePolicyJson(writer, http.StatusUnprocessableEntity, map[string]any{"code": "requested_kind_unavailable", "error": err.Error()})
		return
	}
	created := make([]policyv2.TargetList, 0, len(requestedKinds))
	for _, kind := range requestedKinds {
		content := preview.Domain
		label := "域名"
		if kind == policy.KindIP {
			content = preview.IP
			label = "IP"
		}
		targetID := "preset:" + preset.ID + ":" + kind
		target, findErr := device.repository.FindTargetListByPresetKind(request.Context(), preset.ID, kind)
		if errors.Is(findErr, policyv2.ErrTargetListNotFound) {
			target, findErr = device.repository.SaveTargetList(request.Context(), policyv2.TargetList{
				ID: targetID, Name: preset.Name + " · " + label, Kind: kind,
				SourceType: policyv2.TargetSourceTypePreset, PresetID: preset.ID, URL: preset.URLForKind(kind),
				Schedule: "7d", Enabled: true, NextRunAt: time.Now().UTC().Add(7 * 24 * time.Hour),
			})
		}
		if findErr == nil && target.URL != preset.URLForKind(kind) {
			target.URL = preset.URLForKind(kind)
			target, findErr = device.repository.SaveTargetList(request.Context(), target)
		}
		if findErr != nil {
			writePolicyJson(writer, http.StatusConflict, map[string]any{"code": "target_list_unavailable", "error": findErr.Error()})
			return
		}
		versions, err := device.repository.ListTargetListVersions(request.Context(), target.ID)
		if err != nil {
			writePolicyJson(writer, http.StatusServiceUnavailable, map[string]any{"code": "target_list_unavailable", "error": err.Error()})
			return
		}
		duplicate := false
		for _, version := range versions {
			if version.SHA256 == content.SHA256 {
				duplicate = true
				break
			}
		}
		if !duplicate {
			version, rules, err := content.PendingVersion(device.device.ID, target.ID, uuid.NewString())
			if err != nil {
				writePolicyJson(writer, http.StatusUnprocessableEntity, map[string]any{"code": "preset_preview_invalid", "error": err.Error()})
				return
			}
			targetVersion := policyv2.TargetListVersion{ID: version.ID, TargetListID: target.ID, SHA256: version.SHA256, CompressedYAML: version.CompressedYAML, State: version.State, Error: version.Error, HTTPStatus: version.HTTPStatus, Counts: content.Counts(), CreatedAt: version.CreatedAt}
			targetRules := make([]policyv2.TargetListRule, len(rules))
			for index, rule := range rules {
				targetRules[index] = policyv2.TargetListRule{VersionID: version.ID, RuleType: rule.RuleType, Domain: rule.Domain}
			}
			if err := device.repository.SavePendingTargetListVersion(request.Context(), targetVersion, targetRules); err != nil {
				writePolicyJson(writer, http.StatusServiceUnavailable, map[string]any{"code": "target_list_unavailable", "error": err.Error()})
				return
			}
		}
		target, err = device.repository.GetTargetList(request.Context(), target.ID)
		if err != nil {
			writePolicyJson(writer, http.StatusServiceUnavailable, map[string]any{"code": "target_list_unavailable", "error": err.Error()})
			return
		}
		created = append(created, target)
	}
	s.discardApplicationPresetPreview(previewID)
	sort.Slice(created, func(i, j int) bool { return created[i].ID < created[j].ID })
	writePolicyJson(writer, http.StatusOK, map[string]any{"preset": preset, "targetLists": created})
}

func (s *Server) existingPresetTargetIDs(request *http.Request, device policyDeviceContext, preset applicationpreset.ApplicationPreset) []string {
	ids := make([]string, 0, 2)
	for _, kind := range []string{policy.KindDomain, policy.KindIP} {
		if target, err := device.repository.FindTargetListByPresetKind(request.Context(), preset.ID, kind); err == nil && target.URL == preset.URLForKind(kind) {
			ids = append(ids, target.ID)
		}
	}
	return ids
}

func (s *Server) saveApplicationPresetPreview(entry applicationPresetPreview) string {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	if s.presetPreviews == nil {
		s.presetPreviews = make(map[string]applicationPresetPreview)
	}
	now := time.Now().UTC()
	for id, candidate := range s.presetPreviews {
		if !candidate.ExpiresAt.After(now) {
			delete(s.presetPreviews, id)
		}
	}
	id := uuid.NewString()
	s.presetPreviews[id] = entry
	return id
}

func (s *Server) applicationPresetPreview(id, deviceID, presetID string) (applicationPresetPreview, bool) {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	entry, ok := s.presetPreviews[id]
	if !ok || entry.DeviceID != deviceID || entry.PresetID != presetID || !entry.ExpiresAt.After(time.Now().UTC()) {
		if ok {
			delete(s.presetPreviews, id)
		}
		return applicationPresetPreview{}, false
	}
	return entry, true
}

func (s *Server) discardApplicationPresetPreview(id string) {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	delete(s.presetPreviews, id)
}
