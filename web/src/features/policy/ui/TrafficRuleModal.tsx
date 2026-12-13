import { useEffect, useMemo, useRef, useState } from 'react'
import { Badge } from '../../../ui/Badge'
import { Button } from '../../../ui/Button'
import { Field, Input } from '../../../ui/inputs'
import { Modal } from '../../../ui/Modal'
import { Toggle } from '../../../ui/Toggle'
import { errorMessage } from '../../../lib/api'
import {
  fetchPolicyDiscoverySnapshot,
  generatePolicyPlan,
  initialIncludeKeywordDomains,
  type ApplicationPresetSelection,
  type Egress,
  type InternetEgressDiscovery,
  type PlanEnvelope,
  type PolicyDiscovery,
  type PolicyPlanProposal,
  type PolicyTerminal,
  type RoutingRule,
  type RoutingSourceScope,
  type Subject,
  type TargetList,
  type TrafficIngressScope,
  type TrafficRuleAction,
  type TrafficRuleTargetScope,
} from '../canonical'
import type { InternetEgressCandidates } from '../api'
import { accessScheduleSummary, alwaysAccessSchedule, normalizeAccessSchedule, validateAccessSchedule, type AccessSchedule } from '../schedule'
import { parseSourcePrefixLines, sourceIsValid, unifiedSourceIsValid, type RoutingInterfaceSource } from '../source'
import { AccessScheduleEditor } from './AccessScheduleEditor'
import { EgressFields } from './EgressFields'
import { defaultEgressDraft, egressDraftErrors, egressDraftFrom } from './egressDraft'
import { InternetEgressModal } from './InternetEgressModal'
import { Notice } from './Notice'
import { PlanReviewBody, type PlanSummaryEntry } from './PlanReview'
import { RoutingSourcePicker, type RoutingSourceSelectionKind } from './RoutingSourcePicker'
import { TargetListModal } from './TargetListModal'
import { TargetSelector, type PresetPresentation } from './TargetSelector'

export type TrafficRuleEditorContext = {
  egresses: Egress[]
  rules: RoutingRule[]
  targetLists: TargetList[]
  terminals: PolicyTerminal[]
  trafficIngress: TrafficIngressScope
}

type TrafficRuleModalProps = {
  deviceID: string
  /** null = 新建规则 */
  rule: RoutingRule | null
  context: TrafficRuleEditorContext
  onClose: () => void
  onApplied: () => void | Promise<void>
}

const CUSTOM_EGRESS_ID = '__custom_new__'

function initialSourceKind(rule: RoutingRule | null): RoutingSourceSelectionKind {
  const scope = rule?.sourceScope
  if (!scope) return rule ? 'legacy' : 'all'
  if (scope.kind === 'interface-list') return 'interface'
  return scope.kind
}

function initialSourceInterfaces(rule: RoutingRule | null): string[] {
  const scope = rule?.sourceScope
  if (!scope || scope.kind !== 'interface') return []
  return scope.interfaces?.length ? [...scope.interfaces] : scope.name ? [scope.name] : []
}

function initialSourceInterfaceLists(rule: RoutingRule | null): string[] {
  const scope = rule?.sourceScope
  if (!scope) return []
  if (scope.kind === 'interface-list') return scope.name ? [scope.name] : []
  return scope.kind === 'interface' && scope.interfaceLists?.length ? [...scope.interfaceLists] : []
}

function egressSummaryLine(egress: Egress): string {
  const lines = egress.families
    .filter((family) => family.enabled)
    .map((family) => {
      const endpoint =
        family.wanSource === 'next-hop' || !family.wanInterface
          ? `下一跳 ${family.gateway || '未设置'}`
          : `${family.wanInterface}${family.gateway ? ` · ${family.gateway}` : ''}`
      return `${family.family.toUpperCase()} ${endpoint}`
    })
  return lines.join('；') || '未启用协议族'
}

function targetNamesForSummary(targetListIDs: string[], targetLists: TargetList[], presetPresentations: PresetPresentation[]): string {
  const names: string[] = []
  const unresolvedPresets = new Set<string>()
  for (const id of targetListIDs) {
    const match = /^preset:([^:]+):(domain|ip)$/.exec(id)
    if (match) {
      unresolvedPresets.add(match[1])
      continue
    }
    names.push(targetLists.find((target) => target.id === id)?.name ?? '目标库')
  }
  for (const presentation of presetPresentations) {
    const kinds = presentation.requestedKinds.filter((kind) => targetListIDs.includes(`preset:${presentation.presetId}:${kind}`))
    if (!kinds.length) continue
    names.push(`${presentation.name} · ${kinds.length === 2 ? '域名/IP' : kinds[0] === 'ip' ? 'IP' : '域名'}`)
    unresolvedPresets.delete(presentation.presetId)
  }
  for (const presetID of unresolvedPresets) {
    names.push(targetLists.find((target) => target.id.startsWith(`preset:${presetID}:`) && targetListIDs.includes(target.id))?.name ?? '应用预设')
  }
  return names.join('、')
}

function sourceSummaryLabel(
  kind: RoutingSourceSelectionKind,
  interfaceSource: RoutingInterfaceSource,
  subject: Subject,
  ingress: TrafficIngressScope,
  terminals: PolicyTerminal[],
): string {
  if (kind === 'all') {
    return interfaceSource.excludePrefixes.length
      ? `全部内网客户端（排除 ${interfaceSource.excludePrefixes.join('、')}）`
      : '全部内网客户端'
  }
  if (kind === 'interface') {
    const names = [...interfaceSource.interfaceLists, ...interfaceSource.interfaces].join('、') || '未选择接口'
    return interfaceSource.excludePrefixes.length ? `${names}（排除 ${interfaceSource.excludePrefixes.join('、')}）` : names
  }
  if (kind === 'device') {
    const byId = new Map(terminals.map((t) => [t.id, t.displayName || t.id]))
    const names = subject.members.map((m) => byId.get(m.terminalId) || m.terminalId)
    return names.length > 3 ? `${names.slice(0, 3).join('、')} 等 ${names.length} 台终端` : names.join('、') || '未选择终端'
  }
  if (kind === 'ip') {
    return subject.prefixes.length > 3 ? `${subject.prefixes.slice(0, 3).join('、')} 等 ${subject.prefixes.length} 项` : subject.prefixes.join('、') || '未填写 IP'
  }
  return [...ingress.interfaceLists, ...ingress.interfaces].join('、') || '旧规则来源'
}

function KeywordDomainSetting({
  targetLists,
  targetListIDs,
  enabled,
  onChange,
}: {
  targetLists: TargetList[]
  targetListIDs: string[]
  enabled: boolean
  onChange: (value: boolean) => void
}) {
  const selectedTargets = targetListIDs
    .map((id) => targetLists.find((target) => target.id === id))
    .filter((target): target is TargetList => Boolean(target))
  const keywordCount = selectedTargets.reduce((sum, target) => sum + (target.counts['DOMAIN-KEYWORD'] ?? 0), 0)
  const hasUnmaterializedPreset = targetListIDs.some((id) => id.startsWith('preset:'))
  const countSummary =
    keywordCount > 0
      ? `当前所选目标库包含 ${keywordCount} 条 DOMAIN-KEYWORD 规则。`
      : hasUnmaterializedPreset
        ? '应用预设的关键字条数将在预览变更计划时由后端计算。'
        : '当前所选目标库暂无关键字域名规则。'

  return (
    <details className="pol-disclosure">
      <summary>高级选项：关键字域名（DOMAIN-KEYWORD）</summary>
      <div className="pol-disclosure-body">
        <label className="pol-check">
          <input type="checkbox" checked={enabled} onChange={(event) => onChange(event.target.checked)} />
          <span>启用 DOMAIN-KEYWORD 正则匹配</span>
        </label>
        <p className="pol-hint">
          启用后将通过 RouterOS DNS regexp 匹配关键字域名；RouterOS 会优先于普通 DOMAIN / DOMAIN-SUFFIX 命中 regexp。{countSummary}
        </p>
      </div>
    </details>
  )
}

export function TrafficRuleModal({ deviceID, rule, context, onClose, onApplied }: TrafficRuleModalProps) {
  const activeEgresses = useMemo(
    () => context.egresses.filter((egress) => !egress.pendingDeletion),
    [context.egresses],
  )
  const initialAction: TrafficRuleAction = rule?.action ?? 'egress'
  const initialTargetScope: TrafficRuleTargetScope = rule?.targetScope ?? 'targets'
  const initialExistingEgress = useMemo(
    () => (rule?.egressId ? activeEgresses.find((egress) => egress.id === rule.egressId) ?? null : null),
    [activeEgresses, rule],
  )

  const [ruleName, setRuleName] = useState(rule?.name ?? '')
  const [enabled, setEnabled] = useState(rule?.enabled ?? true)
  const [action, setAction] = useState<TrafficRuleAction>(initialAction)
  const [targetScope, setTargetScope] = useState<TrafficRuleTargetScope>(initialTargetScope)
  const [includeKeywordDomains, setIncludeKeywordDomains] = useState(() => initialIncludeKeywordDomains(rule))
  const [schedule, setSchedule] = useState<AccessSchedule>(() => normalizeAccessSchedule(rule?.schedule ?? alwaysAccessSchedule()))

  // Source state
  const [sourceKind, setSourceKind] = useState<RoutingSourceSelectionKind>(() => initialSourceKind(rule))
  const [sourceInterfaces, setSourceInterfaces] = useState<string[]>(() => initialSourceInterfaces(rule))
  const [sourceInterfaceLists, setSourceInterfaceLists] = useState<string[]>(() => initialSourceInterfaceLists(rule))
  const [excludeText, setExcludeText] = useState(() => (rule?.sourceScope?.excludePrefixes ?? []).join('\n'))
  const [ipText, setIpText] = useState(() => (rule?.sourceScope?.kind === 'ip' ? rule.subject.prefixes.join('\n') : ''))
  const [subject, setSubject] = useState<Subject>(() =>
    rule?.subject
      ? { mode: rule.subject.mode, members: rule.subject.members.map((m) => ({ ...m })), prefixes: [...rule.subject.prefixes] }
      : { mode: 'selected', members: [], prefixes: [] },
  )
  const [trafficIngress, setTrafficIngress] = useState<TrafficIngressScope>(() => ({
    interfaceLists: [...(rule?.sourceScope ? [] : rule?.ingress?.interfaceLists ?? context.trafficIngress.interfaceLists)],
    interfaces: [...(rule?.sourceScope ? [] : rule?.ingress?.interfaces ?? context.trafficIngress.interfaces)],
  }))

  // Target state
  const [targetListIDs, setTargetListIDs] = useState<string[]>(() => [...(rule?.targetListIds ?? [])])
  const [targetLists, setTargetLists] = useState<TargetList[]>(() => [...context.targetLists])
  const [creatingTargetKind, setCreatingTargetKind] = useState<'domain' | 'ip' | null>(null)
  const [presetPresentations, setPresetPresentations] = useState<PresetPresentation[]>([])
  const [blockInterfaceMode, setBlockInterfaceMode] = useState<'auto' | 'custom'>(() =>
    rule?.internetInterfaces && rule.internetInterfaces.length > 0 ? 'custom' : 'auto',
  )
  const [customInternetInterfaces, setCustomInternetInterfaces] = useState<string[]>(() => [
    ...(rule?.internetInterfaces ?? []),
  ])

  // Egress state (quick-pick existing OR custom new/edited egress)
  const [selectedEgressID, setSelectedEgressID] = useState<string>(() => {
    if (initialExistingEgress) return initialExistingEgress.id
    if (activeEgresses.length > 0 && !rule) return activeEgresses[0].id
    return CUSTOM_EGRESS_ID
  })
  const [editSelectedEgress, setEditSelectedEgress] = useState(false)
  const [egressDraft, setEgressDraft] = useState<Egress>(() =>
    initialExistingEgress ? egressDraftFrom(initialExistingEgress) : defaultEgressDraft(),
  )

  // Discovery facts
  const [discovery, setDiscovery] = useState<PolicyDiscovery | null>(null)
  const [discoveryError, setDiscoveryError] = useState<string | null>(null)
  const [sourceSelectors, setSourceSelectors] = useState<Awaited<ReturnType<typeof fetchPolicyDiscoverySnapshot>>['sourceSelectors'] | null>(null)
  const [sourceSelectorError, setSourceSelectorError] = useState<string | null>(null)
  const [internetEgressDiscovery, setInternetEgressDiscovery] = useState<InternetEgressDiscovery | null>(null)

  // Plan preview & InternetEgressModal state
  const [generating, setGenerating] = useState(false)
  const [applying, setApplying] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [plan, setPlan] = useState<PlanEnvelope | null>(null)
  const [planSummary, setPlanSummary] = useState<PlanSummaryEntry[] | null>(null)
  const [internetCandidates, setInternetCandidates] = useState<InternetEgressCandidates | null>(null)
  const generationInFlightRef = useRef(false)

  useEffect(() => {
    let active = true
    fetchPolicyDiscoverySnapshot(deviceID)
      .then((value) => {
        if (!active) return
        setDiscovery(value.discovery)
        setDiscoveryError(null)
        setSourceSelectors(value.sourceSelectors)
        setSourceSelectorError(null)
        setInternetEgressDiscovery(value.internetEgresses ?? null)
      })
      .catch((loadError) => {
        if (!active) return
        const message = errorMessage(loadError, '设备接口拓扑读取失败')
        setDiscoveryError(message)
        setSourceSelectorError(message)
      })
    return () => {
      active = false
    }
  }, [deviceID])

  const autoDetectedInternetEgresses = useMemo(() => {
    if (!internetEgressDiscovery) return []
    return Array.from(
      new Set([
        ...(internetEgressDiscovery.egresses.ipv4 ?? []),
        ...(internetEgressDiscovery.egresses.ipv6 ?? []),
      ]),
    ).sort()
  }, [internetEgressDiscovery])

  const selectableBlockInterfaces = useMemo(() => {
    const autoSet = new Set(autoDetectedInternetEgresses)
    const byName = new Map<string, { name: string; type: string; running: boolean; isAutoWAN: boolean; reason?: string }>()
    for (const list of Object.values(internetEgressDiscovery?.candidates ?? {})) {
      for (const candidate of list) {
        if (!candidate.interface || byName.has(candidate.interface)) continue
        byName.set(candidate.interface, {
          name: candidate.interface,
          type: candidate.type,
          running: candidate.running,
          isAutoWAN: autoSet.has(candidate.interface),
          reason: candidate.reason,
        })
      }
    }
    for (const iface of discovery?.wans ?? []) {
      if (!iface.interface || byName.has(iface.interface)) continue
      byName.set(iface.interface, {
        name: iface.interface,
        type: iface.type,
        running: iface.running,
        isAutoWAN: autoSet.has(iface.interface),
      })
    }
    for (const saved of customInternetInterfaces) {
      if (saved && !byName.has(saved)) {
        byName.set(saved, {
          name: saved,
          type: '已保存接口',
          running: false,
          isAutoWAN: autoSet.has(saved),
        })
      }
    }
    const rank = (item: { isAutoWAN: boolean; type: string; name: string }) => {
      if (item.isAutoWAN) return 0
      const t = `${item.type} ${item.name}`.toLowerCase()
      if (/ppp|wan|wg|wireguard|lte|wwan|tun|ovpn|l2tp/.test(t)) return 1
      return 2
    }
    return Array.from(byName.values()).sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name))
  }, [autoDetectedInternetEgresses, customInternetInterfaces, discovery, internetEgressDiscovery])

  const interfaceSource: RoutingInterfaceSource = useMemo(
    () => ({
      interfaces: sourceInterfaces,
      interfaceLists: sourceInterfaceLists,
      excludePrefixes: parseSourcePrefixLines(excludeText),
    }),
    [excludeText, sourceInterfaceLists, sourceInterfaces],
  )

  const typedSubject: Subject = useMemo(() => {
    if (sourceKind === 'ip') return { mode: 'selected', members: [], prefixes: parseSourcePrefixLines(ipText) }
    if (sourceKind === 'device') return { mode: 'selected', members: subject.members, prefixes: [] }
    if (sourceKind === 'all' || sourceKind === 'interface') return { mode: 'all', members: [], prefixes: [] }
    return subject
  }, [ipText, sourceKind, subject])

  const usingCustomEgress = selectedEgressID === CUSTOM_EGRESS_ID || editSelectedEgress
  const chosenExistingEgress = useMemo(
    () => activeEgresses.find((egress) => egress.id === selectedEgressID) ?? null,
    [activeEgresses, selectedEgressID],
  )

  const validationErrors = useMemo(() => {
    const errors: string[] = []
    if (!ruleName.trim()) errors.push('请填写规则名称')
    if (sourceKind === 'legacy') {
      if (!sourceIsValid(subject, trafficIngress)) errors.push('来源配置不完整，请检查旧版来源设置')
    } else if (!unifiedSourceIsValid(sourceKind, interfaceSource, typedSubject)) {
      if (sourceKind === 'all') errors.push('排除的 IP / CIDR 格式无效')
      else if (sourceKind === 'interface') errors.push('请至少选择一个 RouterOS 接口或接口列表，并确保排除地址格式有效')
      else if (sourceKind === 'device') errors.push('请至少勾选一台终端设备')
      else if (sourceKind === 'ip') errors.push('请填写至少一个有效的来源 IP、CIDR 或 IP 段')
    }
    if (targetScope === 'targets') {
      if (!targetListIDs.length) errors.push('请至少选择一个目标库或应用预设，或改选「整个互联网」')
      else {
        const targetByID = new Map(targetLists.map((t) => [t.id, t]))
        const missing = targetListIDs.filter((id) => !id.startsWith('preset:') && (!targetByID.get(id) || targetByID.get(id)?.pendingDeletion))
        if (missing.length) errors.push(`所选目标库已不可用：${missing.join('、')}`)
      }
    }
    if (action === 'egress') {
      if (usingCustomEgress) {
        errors.push(...egressDraftErrors(egressDraft, discovery, false))
      } else if (!chosenExistingEgress) {
        errors.push('请选择一个已有出口，或切换为自定义出口')
      }
    }
    if (action === 'block' && targetScope === 'internet' && blockInterfaceMode === 'custom' && customInternetInterfaces.length === 0) {
      errors.push('自定义阻断出口模式下，请至少勾选一个要阻断的出口接口')
    }
    const scheduleError = validateAccessSchedule(schedule)
    if (scheduleError) errors.push(scheduleError)
    return errors
  }, [
    action,
    blockInterfaceMode,
    chosenExistingEgress,
    customInternetInterfaces.length,
    discovery,
    egressDraft,
    interfaceSource,
    ruleName,
    schedule,
    sourceKind,
    subject,
    targetListIDs,
    targetLists,
    targetScope,
    trafficIngress,
    typedSubject,
    usingCustomEgress,
  ])

  const buildProposal = (): { proposal: PolicyPlanProposal; summary: PlanSummaryEntry[] } => {
    let sourceScope: RoutingSourceScope | undefined
    if (sourceKind === 'all') {
      sourceScope = {
        kind: 'all',
        ...(interfaceSource.excludePrefixes.length ? { excludePrefixes: interfaceSource.excludePrefixes } : {}),
      }
    } else if (sourceKind === 'interface') {
      sourceScope = {
        kind: 'interface',
        interfaces: interfaceSource.interfaces,
        interfaceLists: interfaceSource.interfaceLists,
        ...(interfaceSource.excludePrefixes.length ? { excludePrefixes: interfaceSource.excludePrefixes } : {}),
      }
    } else if (sourceKind === 'device') {
      sourceScope = { kind: 'device' }
    } else if (sourceKind === 'ip') {
      sourceScope = { kind: 'ip' }
    }

    const maxPriority = context.rules.reduce((max, item) => Math.max(max, item.priority || 0), 0)
    const nextPriority = rule ? rule.priority : maxPriority + 10

    const presetSelections: ApplicationPresetSelection[] =
      targetScope === 'targets'
        ? presetPresentations
            .filter((p) => p.previewId && p.requestedKinds.some((k) => targetListIDs.includes(`preset:${p.presetId}:${k}`)))
            .map((p) => ({ presetId: p.presetId, previewId: p.previewId, requestedKinds: p.requestedKinds }))
        : []

    const routingRule: RoutingRule = {
      id: rule?.id ?? '',
      name: ruleName.trim(),
      action,
      targetScope,
      ...(action === 'block' && targetScope === 'internet' && blockInterfaceMode === 'custom'
        ? { internetInterfaces: [...customInternetInterfaces].sort() }
        : {}),
      schedule,
      subject: typedSubject,
      ingress: sourceKind === 'legacy' ? trafficIngress : { interfaceLists: [], interfaces: [] },
      ...(sourceScope ? { sourceScope } : {}),
      targetListIds: targetScope === 'targets' ? targetListIDs : [],
      egressId: action === 'egress' ? (selectedEgressID === CUSTOM_EGRESS_ID ? '' : selectedEgressID) : '',
      priority: nextPriority,
      enabled,
      includeKeywordDomains: targetScope === 'targets' ? includeKeywordDomains : false,
      revision: rule?.revision ?? 0,
    }

    const proposal: PolicyPlanProposal = {
      routingRule,
      ...(action === 'egress' && usingCustomEgress
        ? {
            egress: {
              ...egressDraft,
              id: selectedEgressID === CUSTOM_EGRESS_ID ? '' : egressDraft.id,
              name: egressDraft.name.trim() || ruleName.trim(),
            },
          }
        : {}),
      ...(presetSelections.length ? { presetSelections } : {}),
    }

    const actionSummary =
      action === 'block'
        ? '阻断（Blackhole · TCP Reset / UDP 丢弃）'
        : action === 'direct'
          ? '默认路由（直连放行 · 保留 FastTrack）'
          : usingCustomEgress
            ? `指定出口 · ${egressDraft.name.trim() || '自定义出口'}（${egressSummaryLine(egressDraft)}）`
            : `指定出口 · ${chosenExistingEgress?.name || selectedEgressID}（${chosenExistingEgress ? egressSummaryLine(chosenExistingEgress) : ''}）`

    const scheduleText =
      schedule.mode === 'weekly'
        ? `${accessScheduleSummary(schedule)}${action === 'block' ? '（窗口内立即切断现有与新建连接）' : '（仅作用于窗口内的新建连接）'}`
        : '全天生效'

    const targetSummary =
      targetScope === 'internet'
        ? action === 'block'
          ? blockInterfaceMode === 'custom'
            ? `整个互联网（仅阻断出口：${customInternetInterfaces.join('、')}；自动排除私网/内网）`
            : `整个互联网（自动识别出口${autoDetectedInternetEgresses.length ? `：${autoDetectedInternetEgresses.join('、')}` : ''}；自动排除私网与 WG 组网段）`
          : '整个互联网（自动排除内网与私网网段）'
        : targetNamesForSummary(targetListIDs, targetLists, presetPresentations)

    const summary: PlanSummaryEntry[] = [
      ['规则名称', `${ruleName.trim()}${enabled ? '' : '（已停用）'}`],
      ['匹配来源', sourceSummaryLabel(sourceKind, interfaceSource, typedSubject, trafficIngress, context.terminals)],
      ['匹配目标', targetSummary],
      ['执行动作', actionSummary],
      ['生效时间', scheduleText],
    ]

    return { proposal, summary }
  }

  const runPreview = async (internetEgresses?: Record<string, string[]>) => {
    if (generationInFlightRef.current || validationErrors.length > 0) return
    generationInFlightRef.current = true
    setGenerating(true)
    setError(null)
    try {
      const { proposal, summary } = buildProposal()
      const envelope = await generatePolicyPlan(deviceID, 'routing-policy', proposal, internetEgresses)
      const needsInternetPick =
        envelope.plan.blockers.some((b) => b.code === 'access_internet_egress_unavailable') &&
        envelope.plan.internetEgressCandidates &&
        Object.keys(envelope.plan.internetEgressCandidates).length > 0
      if (needsInternetPick && !internetEgresses) {
        setInternetCandidates(envelope.plan.internetEgressCandidates!)
        return
      }
      setInternetCandidates(null)
      setPlanSummary(summary)
      setPlan(envelope)
    } catch (previewError) {
      setError(errorMessage(previewError, '变更计划生成失败'))
    } finally {
      generationInFlightRef.current = false
      setGenerating(false)
    }
  }

  const handleSelectExistingEgress = (id: string) => {
    setSelectedEgressID(id)
    setEditSelectedEgress(false)
    if (id === CUSTOM_EGRESS_ID) {
      setEgressDraft(defaultEgressDraft())
    } else {
      const found = activeEgresses.find((egress) => egress.id === id)
      if (found) setEgressDraft(egressDraftFrom(found))
    }
  }

  const toggleLegacyIngress = (candidate: PolicyDiscovery['trafficIngress'][number]) => {
    if (candidate.kind === 'interface-list') {
      const selected = trafficIngress.interfaceLists.includes(candidate.name)
      setTrafficIngress((current) => ({
        interfaceLists: selected ? current.interfaceLists.filter((n) => n !== candidate.name) : [...current.interfaceLists, candidate.name],
        interfaces: selected ? current.interfaces : current.interfaces.filter((n) => !candidate.include.includes(n) && !candidate.staticMembers.includes(n)),
      }))
    } else {
      const selected = trafficIngress.interfaces.includes(candidate.name)
      setTrafficIngress((current) => ({
        ...current,
        interfaces: selected ? current.interfaces.filter((n) => n !== candidate.name) : [...current.interfaces, candidate.name],
      }))
    }
  }

  const scheduleMeta =
    action === 'block'
      ? {
          verb: '阻断',
          note: '按目标 RouterOS 本地时区执行；时间窗口内会立即切断现有与新建连接，窗口外放行。',
        }
      : action === 'direct'
        ? {
            verb: '直连放行',
            note: '按目标 RouterOS 本地时区执行；仅作用于时间窗口内的新建连接，窗口前已建立的连接不会被强制切断。',
          }
        : {
            verb: '走指定出口',
            note: '按目标 RouterOS 本地时区执行；仅作用于时间窗口内的新建连接，窗口前已建立的连接不会被强制切断。',
          }

  const busy = generating || applying

  return (
    <>
      <Modal
        open
        persistent={busy}
        onClose={() => {
          if (!busy) onClose()
        }}
        title={plan ? '审查并应用流量规则变更' : rule ? `编辑流量规则 · ${rule.name}` : '新建流量规则'}
        maxWidth={plan ? 820 : 800}
        footer={
          plan ? null : (
            <>
              <Button disabled={busy} onClick={onClose}>
                取消
              </Button>
              <Button variant="primary" loading={generating} disabled={validationErrors.length > 0 || busy} onClick={() => void runPreview()}>
                预览变更计划
              </Button>
            </>
          )
        }
      >
        {plan ? (
          <PlanReviewBody
            deviceID={deviceID}
            envelope={plan}
            summary={planSummary ?? undefined}
            onBack={() => setPlan(null)}
            onRepreview={() => void runPreview()}
            onBusyChange={setApplying}
            onApplied={async () => {
              await onApplied()
              onClose()
            }}
          />
        ) : (
          <div className="tr-modal-form">
            {error ? <Notice tone="err" title="无法生成变更计划">{error}</Notice> : null}

            {/* 1. 基本信息 */}
            <section className="pol-section">
              <h4 className="pol-section-title">基本信息</h4>
              <div className="tr-basic-row">
                <Field label="规则名称" className="tr-name-field">
                  <Input
                    value={ruleName}
                    disabled={busy}
                    onChange={setRuleName}
                    placeholder="例如：儿童平板夜间断网 / 观影走软路由 / 家长直连"
                    ariaLabel="规则名称"
                  />
                </Field>
                <div className="tr-enable-field">
                  <span className="field-label">规则状态</span>
                  <div className="tr-enable-toggle">
                    <Toggle checked={enabled} disabled={busy} onChange={setEnabled} label="启用规则" />
                    <span>{enabled ? '启用' : '停用'}</span>
                  </div>
                </div>
              </div>
            </section>

            {/* 2. 匹配来源 */}
            <RoutingSourcePicker
              allowAll
              sourceKind={sourceKind}
              interfaceSource={interfaceSource}
              excludeText={excludeText}
              ipText={ipText}
              sourceSelectors={sourceSelectors}
              sourceSelectorError={sourceSelectorError}
              discovery={discovery}
              trafficIngress={trafficIngress}
              subject={subject}
              terminals={context.terminals}
              busy={busy}
              onKindChange={(nextKind) => {
                setSourceKind(nextKind)
                setError(null)
              }}
              onInterfaceSource={(next) => {
                setSourceInterfaces(next.interfaces)
                setSourceInterfaceLists(next.interfaceLists)
                setError(null)
              }}
              onExcludeText={(text) => {
                setExcludeText(text)
                setError(null)
              }}
              onIpText={(text) => {
                setIpText(text)
                setError(null)
              }}
              onIngress={toggleLegacyIngress}
              onSubject={(next) => {
                setSubject(next)
                setError(null)
              }}
            />

            {/* 3. 匹配目标 */}
            <section className="pol-section">
              <h4 className="pol-section-title">匹配目标（去往哪里）</h4>
              <div className="pol-choice-list pol-choice-row" role="radiogroup" aria-label="匹配目标类型">
                <label className={`pol-choice${targetScope === 'targets' ? ' pol-choice-active' : ''}`}>
                  <input type="radio" checked={targetScope === 'targets'} disabled={busy} onChange={() => setTargetScope('targets')} />
                  <span>
                    <strong>指定目标库 / 应用预设</strong>
                    <small>按域名列表、IP 列表或内置应用预设精确匹配目标。</small>
                  </span>
                </label>
                <label className={`pol-choice${targetScope === 'internet' ? ' pol-choice-active' : ''}`}>
                  <input type="radio" checked={targetScope === 'internet'} disabled={busy} onChange={() => setTargetScope('internet')} />
                  <span>
                    <strong>
                      整个互联网 <Badge tone="accent">自动排除内网</Badge>
                    </strong>
                    <small>匹配全部公网目标；自动排除私网/局域网段与路由器自身，不影响内网互通。</small>
                  </span>
                </label>
              </div>
              {targetScope === 'targets' ? (
                <>
                  <TargetSelector
                    deviceID={deviceID}
                    targetLists={targetLists}
                    selectedIDs={targetListIDs}
                    onChange={setTargetListIDs}
                    onPresetPresentationChange={setPresetPresentations}
                    onCreateTargetList={(kind) => setCreatingTargetKind(kind)}
                  />
                  <KeywordDomainSetting
                    targetLists={targetLists}
                    targetListIDs={targetListIDs}
                    enabled={includeKeywordDomains}
                    onChange={setIncludeKeywordDomains}
                  />
                </>
              ) : (
                <p className="pol-hint">
                  {action === 'block'
                    ? '将阻断所选来源发往互联网出口的全部流量，局域网内访问与路由器管理不受影响。'
                    : action === 'direct'
                      ? '所选来源访问全部公网目标时直接走默认路由表，不再被下方的指定出口或阻断规则拦截。'
                      : '所选来源访问全部公网目标时统一走所选出口，局域网与路由器本地流量自动排除。'}
                </p>
              )}
            </section>

            {/* 4. 执行动作与出口 */}
            <section className="pol-section">
              <h4 className="pol-section-title">执行动作与出口（怎么处理）</h4>
              <div className="pol-choice-list tr-action-grid" role="radiogroup" aria-label="执行动作">
                <label className={`pol-choice tr-action-card tr-action-egress${action === 'egress' ? ' pol-choice-active' : ''}`}>
                  <input type="radio" checked={action === 'egress'} disabled={busy} onChange={() => setAction('egress')} />
                  <span>
                    <strong>指定出口</strong>
                    <small>将命中流量导向选定的 WAN / 旁路由 / 隧道出口</small>
                  </span>
                </label>
                <label className={`pol-choice tr-action-card tr-action-direct${action === 'direct' ? ' pol-choice-active' : ''}`}>
                  <input type="radio" checked={action === 'direct'} disabled={busy} onChange={() => setAction('direct')} />
                  <span>
                    <strong>默认路由（直连放行）</strong>
                    <small>命中即止并走默认路由，保留 FastTrack，适合做例外白名单</small>
                  </span>
                </label>
                <label className={`pol-choice tr-action-card tr-action-block${action === 'block' ? ' pol-choice-active' : ''}`}>
                  <input type="radio" checked={action === 'block'} disabled={busy} onChange={() => setAction('block')} />
                  <span>
                    <strong>阻断（Blackhole）</strong>
                    <small>立即拒绝命中流量（TCP Reset / UDP 丢弃），等同访问控制</small>
                  </span>
                </label>
              </div>

              {action === 'block' && targetScope === 'internet' ? (
                <div className="tr-block-egress-box">
                  <span className="field-label">阻断出口范围（区分 PPPoE 与 WireGuard 等隧道）</span>
                  <div className="pol-choice-list pol-choice-row" role="radiogroup" aria-label="互联网阻断出口范围">
                    <label className={`pol-choice${blockInterfaceMode === 'auto' ? ' pol-choice-active' : ''}`}>
                      <input
                        type="radio"
                        checked={blockInterfaceMode === 'auto'}
                        disabled={busy}
                        onChange={() => setBlockInterfaceMode('auto')}
                      />
                      <span>
                        <strong>自动识别全部互联网出口（推荐）</strong>
                        <small>
                          {autoDetectedInternetEgresses.length
                            ? `当前自动识别：${autoDetectedInternetEgresses.join('、')}。`
                            : '按 RouterOS 默认路由自动识别出口接口。'}
                          自动排除 RFC1918 / 100.64.0.0/10 / fc00::/7 私网与本地 LAN，WireGuard 私网组网默认放行。
                        </small>
                      </span>
                    </label>
                    <label className={`pol-choice${blockInterfaceMode === 'custom' ? ' pol-choice-active' : ''}`}>
                      <input
                        type="radio"
                        checked={blockInterfaceMode === 'custom'}
                        disabled={busy}
                        onChange={() => {
                          setBlockInterfaceMode('custom')
                          if (customInternetInterfaces.length === 0 && autoDetectedInternetEgresses.length > 0) {
                            setCustomInternetInterfaces([...autoDetectedInternetEgresses])
                          }
                        }}
                      />
                      <span>
                        <strong>自定义指定要阻断的出口接口</strong>
                        <small>只阻断经勾选接口（如 pppoe-out1）访问公网；未勾选的出口（如 wg0）不受此规则阻断。</small>
                      </span>
                    </label>
                  </div>

                  {blockInterfaceMode === 'custom' ? (
                    <div className="tr-block-iface-list" role="group" aria-label="选择要阻断的出口接口">
                      {selectableBlockInterfaces.length > 0 ? (
                        selectableBlockInterfaces.map((item) => {
                          const checked = customInternetInterfaces.includes(item.name)
                          return (
                            <label key={item.name} className={`pol-choice${checked ? ' pol-choice-active' : ''}`}>
                              <input
                                type="checkbox"
                                checked={checked}
                                disabled={busy}
                                onChange={() =>
                                  setCustomInternetInterfaces((current) =>
                                    current.includes(item.name)
                                      ? current.filter((name) => name !== item.name)
                                      : [...current, item.name],
                                  )
                                }
                              />
                              <span>
                                <strong>
                                  {item.name}
                                  {item.isAutoWAN ? <Badge tone="accent">默认互联网出口</Badge> : null}
                                  {item.running ? <Badge tone="ok">运行中</Badge> : <Badge tone="neutral">未运行</Badge>}
                                </strong>
                                <small>{item.type || 'interface'}</small>
                              </span>
                            </label>
                          )
                        })
                      ) : (
                        <p className="pol-hint">暂未读取到可选 RouterOS 接口，请检查设备连接后重试。</p>
                      )}
                      <small className="faint">
                        说明：即使勾选了某接口，发往私网网段（10.0.0.0/8、172.16.0.0/12、192.168.0.0/16、100.64.0.0/10、fc00::/7）和本地 LAN 的流量仍自动放行；未勾选的出口（例如 WireGuard 隧道）完全不受本规则限制。
                      </small>
                    </div>
                  ) : null}
                </div>
              ) : null}

              {action === 'egress' ? (
                <div className="tr-egress-box">
                  {discoveryError ? <Notice tone="warn" title="出口接口发现异常">{discoveryError}</Notice> : null}
                  {activeEgresses.length > 0 ? (
                    <div className="tr-egress-picker">
                      <span className="field-label">选择策略出口</span>
                      <div className="pol-choice-list" role="radiogroup" aria-label="选择策略出口">
                        {activeEgresses.map((egress) => (
                          <label key={egress.id} className={`pol-choice${selectedEgressID === egress.id ? ' pol-choice-active' : ''}`}>
                            <input
                              type="radio"
                              checked={selectedEgressID === egress.id}
                              disabled={busy}
                              onChange={() => handleSelectExistingEgress(egress.id)}
                            />
                            <span>
                              <strong>
                                {egress.name}
                                {!egress.enabled ? <Badge tone="warn">已停用</Badge> : null}
                              </strong>
                              <small className="num">{egressSummaryLine(egress)}</small>
                            </span>
                          </label>
                        ))}
                        <label className={`pol-choice${selectedEgressID === CUSTOM_EGRESS_ID ? ' pol-choice-active' : ''}`}>
                          <input
                            type="radio"
                            checked={selectedEgressID === CUSTOM_EGRESS_ID}
                            disabled={busy}
                            onChange={() => handleSelectExistingEgress(CUSTOM_EGRESS_ID)}
                          />
                          <span>
                            <strong>+ 新建 / 自定义出口</strong>
                            <small>配置新的 WAN 接口、旁路由下一跳网关或自定义 DNS 上游</small>
                          </span>
                        </label>
                      </div>
                      {selectedEgressID !== CUSTOM_EGRESS_ID ? (
                        <button
                          type="button"
                          className="link-button tr-egress-edit-toggle"
                          onClick={() => setEditSelectedEgress((v) => !v)}
                        >
                          {editSelectedEgress ? '收起出口参数编辑' : '调整当前出口的接口 / 网关 / DNS 参数'}
                        </button>
                      ) : null}
                    </div>
                  ) : null}

                  {usingCustomEgress ? (
                    <div className="tr-egress-fields-wrap">
                      <Field label="出口名称" hint="留空时自动沿用规则名称">
                        <Input
                          value={egressDraft.name}
                          disabled={busy}
                          onChange={(name) => setEgressDraft((prev) => ({ ...prev, name }))}
                          placeholder={ruleName.trim() || '例如：旁路由 / WAN2'}
                          ariaLabel="出口名称"
                        />
                      </Field>
                      <EgressFields draft={egressDraft} discovery={discovery} readOnly={busy} onChange={setEgressDraft} />
                    </div>
                  ) : null}
                </div>
              ) : null}
            </section>

            {/* 5. 生效时间 */}
            <section className="pol-section">
              <h4 className="pol-section-title">生效时间（何时生效）</h4>
              <AccessScheduleEditor
                value={schedule}
                disabled={busy}
                actionVerb={scheduleMeta.verb}
                note={scheduleMeta.note}
                onChange={setSchedule}
              />
              {schedule.mode === 'weekly' && action !== 'block' ? (
                <Notice tone="info">
                  按周定时的「{action === 'egress' ? '指定出口' : '默认路由'}」规则仅对时间窗口内的<strong>新建连接</strong>生效，窗口开始前已建立的长连接不会被强制中断。
                </Notice>
              ) : null}
            </section>

            {validationErrors.length > 0 ? (
              <div className="tr-validation-hint" role="status">
                <span>请先完善以下配置：</span>
                <span>{validationErrors[0]}</span>
              </div>
            ) : null}
          </div>
        )}
      </Modal>

      {creatingTargetKind ? (
        <TargetListModal
          deviceID={deviceID}
          target={null}
          initialKind={creatingTargetKind}
          onClose={() => setCreatingTargetKind(null)}
          onSaved={({ targetList }) => {
            setTargetLists((current) => [targetList, ...current.filter((item) => item.id !== targetList.id)])
            setTargetListIDs((current) => (current.includes(targetList.id) ? current : [...current, targetList.id]))
            setCreatingTargetKind(null)
          }}
        />
      ) : null}

      {internetCandidates ? (
        <InternetEgressModal
          candidates={internetCandidates}
          busy={generating}
          onClose={() => setInternetCandidates(null)}
          onSubmit={(selection) => void runPreview(selection)}
        />
      ) : null}
    </>
  )
}
