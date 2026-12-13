import { useCallback, useMemo, useState, type DragEvent } from 'react'
import { errorMessage } from '../lib/api'
import { usePolling } from '../shell/usePolling'
import { useShell } from '../shell/useShell'
import { Badge } from '../ui/Badge'
import { Button } from '../ui/Button'
import { Card } from '../ui/Card'
import { EmptyState } from '../ui/EmptyState'
import { FlowPills, type FlowNode } from '../ui/FlowNodes'
import { Modal } from '../ui/Modal'
import { SearchInput } from '../ui/SearchInput'
import { SegTabs } from '../ui/SegTabs'
import { Skeleton } from '../ui/Skeleton'
import { Toggle } from '../ui/Toggle'
import { Tooltip } from '../ui/Tooltip'
import { toast } from '../ui/toastStore'
import {
  deleteRoutingRule,
  fetchUnifiedTrafficOverview,
  generatePolicyPlan,
  saveRoutingRule,
  type Egress,
  type PlanEnvelope,
  type PolicyTerminal,
  type RoutingRule,
  type TargetList,
  type TrafficRuleAction,
  type UnifiedTrafficOverview,
} from '../features/policy/canonical'
import {
  deleteEgress,
  internetEgressCandidatesOf,
  jobIdOf,
  mutationPartialStateOf,
  parsePolicyOverviewMeta,
  setEgressEnabled,
  type InternetEgressCandidates,
  type PolicyOverviewMeta,
} from '../features/policy/api'
import { accessScheduleSummary } from '../features/policy/schedule'
import { InternetEgressModal } from '../features/policy/ui/InternetEgressModal'
import { JobProgress, JobProgressLine } from '../features/policy/ui/JobProgress'
import { Notice } from '../features/policy/ui/Notice'
import { PlanReviewModal } from '../features/policy/ui/PlanReview'
import { TrafficRuleModal } from '../features/policy/ui/TrafficRuleModal'
import { targetCountCap } from '../features/policy/ui/labels'
import { trafficRuleStatus } from '../features/policy/ui/ruleStatus'
import '../features/policy/policy.css'
import './TrafficRulesPage.css'

type ActionFilter = 'all' | TrafficRuleAction
type TrackedJob = { id: string; label: string; successMessage: string }
type PendingInternetAction =
  | { kind: 'review' }
  | { kind: 'reorder'; ruleOrder: string[] }
  | { kind: 'toggle'; rule: RoutingRule }

function ruleActionOf(rule: RoutingRule): TrafficRuleAction {
  return rule.action ?? 'egress'
}

function ruleSourceNodes(rule: RoutingRule, terminalByID: Map<string, PolicyTerminal>): FlowNode[] {
  const { subject } = rule
  if (rule.sourceScope?.kind === 'all') {
    const nodes: FlowNode[] = [{ label: '全部内网客户端' }]
    const exclusions = rule.sourceScope.excludePrefixes ?? []
    for (const prefix of exclusions.slice(0, 2)) nodes.push({ label: `排除 ${prefix}` })
    if (exclusions.length > 2) nodes.push({ label: `排除 +${exclusions.length - 2}` })
    return nodes
  }
  if (rule.sourceScope?.kind === 'interface') {
    const names = Array.from(
      new Set([
        ...(rule.sourceScope.interfaceLists ?? []),
        ...(rule.sourceScope.interfaces ?? []),
        ...(rule.sourceScope.name ? [rule.sourceScope.name] : []),
      ]),
    )
    const nodes: FlowNode[] = names.map((name) => ({ label: name }))
    const exclusions = rule.sourceScope.excludePrefixes ?? []
    for (const prefix of exclusions.slice(0, 2)) nodes.push({ label: `排除 ${prefix}` })
    if (exclusions.length > 2) nodes.push({ label: `排除 +${exclusions.length - 2}` })
    return nodes.length ? nodes : [{ label: '未选择接口' }]
  }
  if (rule.sourceScope?.kind === 'interface-list') return [{ label: rule.sourceScope.name || '未命名接口列表' }]
  if (
    rule.sourceScope?.kind === 'ip' ||
    (!rule.sourceScope && subject.mode === 'selected' && subject.prefixes.length > 0 && subject.members.length === 0)
  ) {
    const nodes: FlowNode[] = subject.prefixes.slice(0, 3).map((prefix) => ({ label: prefix }))
    if (subject.prefixes.length > 3) nodes.push({ label: `+${subject.prefixes.length - 3} 项` })
    return nodes.length ? nodes : [{ label: '未填写 IP' }]
  }
  if (subject.mode === 'all') return [{ label: '全部终端' }]
  const memberStateByID = new Map((rule.members ?? []).map((m) => [m.terminalId, m]))
  const nodes: FlowNode[] = []
  if (subject.mode === 'excluded') {
    nodes.push({ label: '全部终端' })
    if (subject.members.length) nodes.push({ label: `排除 ${subject.members.length} 台` })
  } else {
    for (const member of subject.members.slice(0, 3)) {
      const name = terminalByID.get(member.terminalId)?.displayName || member.terminalId
      const evalState = memberStateByID.get(member.terminalId)
      const cap =
        evalState?.state === 'unresolved'
          ? '未解析'
          : evalState?.state === 'fallback'
            ? '离线回退'
            : member.binding === 'auto'
              ? '自动'
              : '固定'
      nodes.push({ label: name, cap })
    }
    if (subject.members.length > 3) nodes.push({ label: `+${subject.members.length - 3} 台` })
  }
  for (const prefix of subject.prefixes.slice(0, 2)) nodes.push({ label: prefix })
  if (subject.prefixes.length > 2) nodes.push({ label: `+${subject.prefixes.length - 2} 个网段` })
  return nodes.length ? nodes : [{ label: '未选择来源' }]
}

function ruleTargetNodes(rule: RoutingRule, targetByID: Map<string, TargetList>): FlowNode[] {
  if (rule.targetScope === 'internet' || !rule.targetListIds.length) {
    if (ruleActionOf(rule) === 'block' && rule.internetInterfaces && rule.internetInterfaces.length > 0) {
      const cap =
        rule.internetInterfaces.length <= 2
          ? `仅阻断 ${rule.internetInterfaces.join('、')}`
          : `仅阻断 ${rule.internetInterfaces.length} 个出口`
      return [{ label: '整个互联网', cap }]
    }
    return [{ label: '整个互联网', cap: '排除私网' }]
  }
  return rule.targetListIds.map((id) => {
    const target = targetByID.get(id)
    if (target) return { label: target.name, cap: targetCountCap(target) }
    const preset = /^preset:([^:]+):(domain|ip)$/.exec(id)
    if (preset) return { label: `应用预设 · ${preset[1]}` }
    return { label: '未知目标库' }
  })
}

function egressFamilyLines(egress: Egress): string[] {
  const familyOrder = (family: string) => (family === 'ipv4' ? 0 : family === 'ipv6' ? 1 : 2)
  const lines = [...egress.families]
    .filter((family) => family.enabled)
    .sort((left, right) => familyOrder(left.family) - familyOrder(right.family))
    .map((family) => {
      const iface = family.wanInterface.trim()
      const gateway = family.gateway.trim()
      if (!iface || family.wanSource === 'next-hop') return gateway
      return gateway ? `${iface}·${gateway}` : iface
    })
    .filter((line) => line.length > 0)
  return Array.from(new Set(lines))
}

function moveItem<T>(list: T[], fromIndex: number, toIndex: number): T[] {
  if (fromIndex === toIndex || fromIndex < 0 || toIndex < 0 || fromIndex >= list.length || toIndex >= list.length) return list
  const next = [...list]
  const [moved] = next.splice(fromIndex, 1)
  next.splice(toIndex, 0, moved)
  return next
}

function sameOrder(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((id, index) => id === b[index])
}

export default function TrafficRulesPage() {
  const { selectedDeviceId, reloadNonce, navigate } = useShell()
  const [overview, setOverview] = useState<UnifiedTrafficOverview | null>(null)
  const [meta, setMeta] = useState<PolicyOverviewMeta | null>(null)
  const [initialLoading, setInitialLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [trackedJob, setTrackedJob] = useState<TrackedJob | null>(null)
  const [jobError, setJobError] = useState<string | null>(null)
  const [busyId, setBusyId] = useState('')

  // Filter & search
  const [actionFilter, setActionFilter] = useState<ActionFilter>('all')
  const [search, setSearch] = useState('')

  // Editor & modals
  const [editorRule, setEditorRule] = useState<RoutingRule | null | undefined>(undefined)
  const [ruleDeleting, setRuleDeleting] = useState<RoutingRule | null>(null)
  const [deleteRuleError, setDeleteRuleError] = useState<string | null>(null)
  const [reviewPlan, setReviewPlan] = useState<PlanEnvelope | null>(null)
  const [reviewGenerating, setReviewGenerating] = useState(false)
  const [internetPrompt, setInternetPrompt] = useState<{ candidates: InternetEgressCandidates; action: PendingInternetAction } | null>(null)

  // Drag-and-drop & step reorder state
  const [draftOrder, setDraftOrder] = useState<string[] | null>(null)
  const [draggingId, setDraggingId] = useState<string | null>(null)
  const [dropTarget, setDropTarget] = useState<{ id: string; position: 'above' | 'below' } | null>(null)

  const load = useCallback(
    async (silent: boolean) => {
      if (!selectedDeviceId) return
      try {
        let nextMeta: PolicyOverviewMeta | null = null
        const nextOverview = await fetchUnifiedTrafficOverview(selectedDeviceId, (raw) => {
          nextMeta = parsePolicyOverviewMeta(raw)
        })
        setOverview(nextOverview)
        setMeta(nextMeta)
        setLoadError(null)
      } catch (error) {
        if (!silent) setLoadError(errorMessage(error, '流量规则读取失败'))
      } finally {
        setInitialLoading(false)
      }
    },
    [selectedDeviceId],
  )

  usePolling(
    () => {
      if (editorRule === undefined && !reviewPlan && !draftOrder) void load(true)
    },
    5000,
    [load, reloadNonce, editorRule, reviewPlan, draftOrder],
  )

  const egressByID = useMemo(() => new Map((overview?.egresses ?? []).map((e) => [e.id, e])), [overview])
  const targetByID = useMemo(() => new Map((overview?.targetLists ?? []).map((t) => [t.id, t])), [overview])
  const terminalByID = useMemo(() => new Map((overview?.terminals ?? []).map((t) => [t.id, t])), [overview])

  const canonicalRuleOrder = useMemo(() => (overview?.rules ?? []).map((r) => r.id), [overview])
  const orderedRules = useMemo(() => {
    const rules = overview?.rules ?? []
    if (!draftOrder) return rules
    const byId = new Map(rules.map((r) => [r.id, r]))
    const ordered: RoutingRule[] = []
    for (const id of draftOrder) {
      const rule = byId.get(id)
      if (rule) {
        ordered.push(rule)
        byId.delete(id)
      }
    }
    for (const remaining of byId.values()) ordered.push(remaining)
    return ordered
  }, [draftOrder, overview])

  const orderDirty = Boolean(draftOrder && !sameOrder(orderedRules.map((r) => r.id), canonicalRuleOrder))

  const counts = useMemo(() => {
    const c = { all: orderedRules.length, egress: 0, direct: 0, block: 0 }
    for (const rule of orderedRules) c[ruleActionOf(rule)] += 1
    return c
  }, [orderedRules])

  const filteredRules = useMemo(() => {
    const keyword = search.trim().toLowerCase()
    return orderedRules.filter((rule) => {
      if (actionFilter !== 'all' && ruleActionOf(rule) !== actionFilter) return false
      if (!keyword) return true
      const egressName = rule.egressId ? egressByID.get(rule.egressId)?.name ?? '' : ''
      const targets = [
        ...rule.targetListIds.map((id) => targetByID.get(id)?.name ?? id),
        ...(rule.internetInterfaces ?? []),
      ].join(' ')
      const sources = [
        ...(rule.sourceScope?.interfaces ?? []),
        ...(rule.sourceScope?.interfaceLists ?? []),
        ...(rule.sourceScope?.excludePrefixes ?? []),
        ...rule.subject.prefixes,
        ...rule.subject.members.map((m) => terminalByID.get(m.terminalId)?.displayName ?? m.terminalId),
      ].join(' ')
      return `${rule.name} ${egressName} ${targets} ${sources}`.toLowerCase().includes(keyword)
    })
  }, [actionFilter, egressByID, orderedRules, search, targetByID, terminalByID])

  const writeBlocked = Boolean(meta && !meta.account.writeAccess)
  const reorderLocked = actionFilter !== 'all' || search.trim().length > 0 || writeBlocked || Boolean(trackedJob) || Boolean(busyId)
  const dirtyEgresses = useMemo(() => (overview?.egresses ?? []).filter((e) => e.pendingDeletion || !e.applied), [overview])
  const desiredMismatch = meta != null && !meta.applied

  const egressRefCount = useMemo(() => {
    const map = new Map<string, number>()
    for (const rule of overview?.rules ?? []) {
      if (ruleActionOf(rule) === 'egress' && rule.egressId) {
        map.set(rule.egressId, (map.get(rule.egressId) ?? 0) + 1)
      }
    }
    return map
  }, [overview])

  const trackJob = (result: { jobId?: string; job?: { id: string } }, label: string, successMessage: string): boolean => {
    const id = jobIdOf(result)
    if (!id) return false
    setJobError(null)
    setTrackedJob({ id, label, successMessage })
    return true
  }

  const openReview = useCallback(
    async (internetEgresses?: Record<string, string[]>) => {
      if (!selectedDeviceId || !overview || reviewGenerating) return
      setReviewGenerating(true)
      try {
        const envelope = await generatePolicyPlan(
          selectedDeviceId,
          overview.egresses.length ? 'structural' : 'initial',
          undefined,
          internetEgresses,
        )
        const needsPick =
          envelope.plan.blockers.some((b) => b.code === 'access_internet_egress_unavailable') &&
          envelope.plan.internetEgressCandidates &&
          Object.keys(envelope.plan.internetEgressCandidates).length > 0
        if (needsPick && !internetEgresses) {
          setInternetPrompt({ candidates: envelope.plan.internetEgressCandidates!, action: { kind: 'review' } })
          return
        }
        setInternetPrompt(null)
        if (!envelope.plan.operations.length && !envelope.plan.blockers.length) {
          toast('RouterOS 已与当前规则同步，没有需要应用的变更', { tone: 'ok' })
          await load(true)
          return
        }
        setReviewPlan(envelope)
      } catch (error) {
        toast(errorMessage(error, '变更计划生成失败'), { tone: 'err' })
      } finally {
        setReviewGenerating(false)
      }
    },
    [load, overview, reviewGenerating, selectedDeviceId],
  )

  const previewReorder = useCallback(
    async (ruleOrder: string[], internetEgresses?: Record<string, string[]>) => {
      if (!selectedDeviceId || reviewGenerating) return
      setReviewGenerating(true)
      try {
        const envelope = await generatePolicyPlan(
          selectedDeviceId,
          'routing-rule-reorder',
          { ruleOrder },
          internetEgresses,
        )
        const needsPick =
          envelope.plan.blockers.some((b) => b.code === 'access_internet_egress_unavailable') &&
          envelope.plan.internetEgressCandidates &&
          Object.keys(envelope.plan.internetEgressCandidates).length > 0
        if (needsPick && !internetEgresses) {
          setInternetPrompt({ candidates: envelope.plan.internetEgressCandidates!, action: { kind: 'reorder', ruleOrder } })
          return
        }
        setInternetPrompt(null)
        setReviewPlan(envelope)
      } catch (error) {
        toast(errorMessage(error, '排序变更计划生成失败'), { tone: 'err' })
      } finally {
        setReviewGenerating(false)
      }
    },
    [reviewGenerating, selectedDeviceId],
  )

  const toggleRule = async (rule: RoutingRule, internetEgresses?: Record<string, string[]>) => {
    if (busyId) return
    setBusyId(rule.id)
    try {
      const result = await saveRoutingRule(selectedDeviceId, { ...rule, enabled: !rule.enabled }, false, internetEgresses)
      setInternetPrompt(null)
      if (
        !trackJob(
          result,
          rule.enabled ? `正在停用「${rule.name}」` : `正在启用「${rule.name}」`,
          rule.enabled ? '规则已停用' : '规则已启用',
        )
      ) {
        toast(rule.enabled ? '规则已停用' : '规则已启用')
        await load(true)
      }
    } catch (error) {
      const candidates = internetEgressCandidatesOf(error)
      if (candidates && !internetEgresses) {
        setInternetPrompt({ candidates, action: { kind: 'toggle', rule } })
        await load(true)
        return
      }
      if (mutationPartialStateOf(error).desiredSaved) {
        toast('规则已保存，但自动同步失败；请点击「审查并应用」恢复', { tone: 'err' })
        await load(true)
      } else {
        toast(errorMessage(error, '规则状态切换失败'), { tone: 'err' })
      }
    } finally {
      setBusyId('')
    }
  }

  const confirmDeleteRule = async () => {
    if (!ruleDeleting || busyId) return
    setBusyId(ruleDeleting.id)
    setDeleteRuleError(null)
    try {
      const result = await deleteRoutingRule(selectedDeviceId, ruleDeleting.id, ruleDeleting.revision)
      const name = ruleDeleting.name
      setRuleDeleting(null)
      if (!trackJob(result, `正在删除「${name}」`, '规则已删除')) {
        toast('规则已删除')
        await load(true)
      }
    } catch (error) {
      const partial = mutationPartialStateOf(error)
      if (partial.deleted || partial.desiredSaved) {
        setRuleDeleting(null)
        toast('规则已从配置删除，但 RouterOS 同步失败；请点击「审查并应用」完成清理', { tone: 'err' })
        await load(true)
      } else {
        setDeleteRuleError(errorMessage(error, '删除规则失败'))
      }
    } finally {
      setBusyId('')
    }
  }

  const handleToggleEgress = async (egress: Egress) => {
    if (busyId) return
    setBusyId(`egress:${egress.id}`)
    try {
      const result = await setEgressEnabled(selectedDeviceId, egress.id, egress.revision, !egress.enabled)
      if (
        !trackJob(
          result,
          egress.enabled ? `正在停用出口「${egress.name}」` : `正在启用出口「${egress.name}」`,
          egress.enabled ? '出口已停用' : '出口已启用',
        )
      ) {
        toast(egress.enabled ? '出口已停用' : '出口已启用')
        await load(true)
      }
    } catch (error) {
      toast(errorMessage(error, '切换出口状态失败'), { tone: 'err' })
    } finally {
      setBusyId('')
    }
  }

  const handleDeleteEgress = async (egress: Egress) => {
    if (busyId) return
    setBusyId(`egress:${egress.id}`)
    try {
      const result = await deleteEgress(selectedDeviceId, egress.id, egress.revision)
      if (!trackJob(result, `正在清理出口「${egress.name}」`, '出口已删除')) {
        toast('出口已删除')
        await load(true)
      }
    } catch (error) {
      toast(errorMessage(error, '删除出口失败'), { tone: 'err' })
    } finally {
      setBusyId('')
    }
  }

  // Reorder helpers
  const applyLocalReorder = (fromIndex: number, toIndex: number) => {
    const currentIDs = orderedRules.map((r) => r.id)
    const nextIDs = moveItem(currentIDs, fromIndex, toIndex)
    setDraftOrder(sameOrder(nextIDs, canonicalRuleOrder) ? null : nextIDs)
  }

  const handleDragStart = (event: DragEvent<HTMLTableRowElement>, ruleID: string) => {
    if (reorderLocked) {
      event.preventDefault()
      return
    }
    setDraggingId(ruleID)
    event.dataTransfer.effectAllowed = 'move'
    event.dataTransfer.setData('text/plain', ruleID)
  }

  const handleDragOver = (event: DragEvent<HTMLTableRowElement>, targetID: string) => {
    if (reorderLocked || !draggingId || draggingId === targetID) return
    event.preventDefault()
    event.dataTransfer.dropEffect = 'move'
    const rect = event.currentTarget.getBoundingClientRect()
    const position: 'above' | 'below' = event.clientY < rect.top + rect.height / 2 ? 'above' : 'below'
    if (dropTarget?.id !== targetID || dropTarget.position !== position) {
      setDropTarget({ id: targetID, position })
    }
  }

  const handleDrop = (event: DragEvent<HTMLTableRowElement>, targetID: string) => {
    event.preventDefault()
    if (reorderLocked || !draggingId || draggingId === targetID) {
      setDraggingId(null)
      setDropTarget(null)
      return
    }
    const ids = orderedRules.map((r) => r.id)
    const fromIndex = ids.indexOf(draggingId)
    let toIndex = ids.indexOf(targetID)
    if (fromIndex >= 0 && toIndex >= 0) {
      const position = dropTarget?.id === targetID ? dropTarget.position : 'below'
      if (position === 'below' && fromIndex > toIndex) toIndex += 1
      if (position === 'above' && fromIndex < toIndex) toIndex -= 1
      applyLocalReorder(fromIndex, toIndex)
    }
    setDraggingId(null)
    setDropTarget(null)
  }

  const handleDragEnd = () => {
    setDraggingId(null)
    setDropTarget(null)
  }

  const handleInternetSubmit = (selection: Record<string, string[]>) => {
    if (!internetPrompt) return
    const pending = internetPrompt.action
    if (pending.kind === 'review') void openReview(selection)
    else if (pending.kind === 'reorder') void previewReorder(pending.ruleOrder, selection)
    else if (pending.kind === 'toggle') void toggleRule(pending.rule, selection)
  }

  if (initialLoading) {
    return (
      <div className="page tr-page">
        <div className="tr-header-bar">
          <Skeleton height={28} width={180} />
          <Skeleton height={34} width={220} />
        </div>
        <Card>
          <Skeleton lines={6} height={18} />
        </Card>
      </div>
    )
  }

  if (loadError && !overview) {
    return (
      <div className="page tr-page">
        <Card>
          <EmptyState icon="⚠️" title="流量规则读取失败" description={loadError} actionLabel="重试" onAction={() => void load(false)} />
        </Card>
      </div>
    )
  }

  return (
    <div className="page tr-page">
      <header className="tr-header-bar">
        <div className="tr-header-main">
          <div className="tr-title-row">
            <h1>流量规则</h1>
            <span className="tr-count-pill">{counts.all} 条规则</span>
          </div>
          <p className="tr-header-sub">按自上而下顺序命中即止，统一管理指定出口分流、默认路由直连放行与访问阻断。</p>
        </div>
        <div className="tr-header-actions">
          <Button size="sm" onClick={() => navigate('target-library')}>
            目标库
          </Button>
          <Button
            size="sm"
            variant={desiredMismatch || dirtyEgresses.length > 0 ? 'primary' : 'ghost'}
            loading={reviewGenerating}
            disabled={writeBlocked || Boolean(trackedJob)}
            onClick={() => void openReview()}
          >
            审查并应用
          </Button>
          <Button size="sm" onClick={() => void load(false)}>
            刷新
          </Button>
          <Button
            size="sm"
            variant="primary"
            disabled={writeBlocked || Boolean(trackedJob)}
            onClick={() => setEditorRule(null)}
          >
            + 新建规则
          </Button>
        </div>
      </header>

      {writeBlocked ? (
        <Notice tone="warn" title="当前 RouterOS 账号仅具备只读权限">
          请在设备管理中为当前设备配置具备写入权限的 RouterOS 账号后，再新建、调整顺序或应用流量规则。
        </Notice>
      ) : null}

      {meta?.health.state === 'degraded' && meta.health.pauseReason && !trackedJob ? (
        <Notice tone="err" title="最近一次 RouterOS 同步失败">
          {meta.health.pauseReason}
        </Notice>
      ) : null}

      {desiredMismatch && !trackedJob && !orderDirty ? (
        <Notice
          tone="warn"
          title="存在尚未同步到 RouterOS 的规则变更"
          action={
            <Button size="sm" variant="primary" loading={reviewGenerating} disabled={writeBlocked} onClick={() => void openReview()}>
              立即审查并应用
            </Button>
          }
        >
          当前目标配置（revision {overview?.state.desiredRevision ?? 0}）与 RouterOS 已应用版本（revision {overview?.state.appliedRevision ?? 0}）不一致，请预览计划并应用。
        </Notice>
      ) : null}

      {trackedJob ? (
        <JobProgress
          deviceID={selectedDeviceId}
          jobId={trackedJob.id}
          domain="policy"
          label={trackedJob.label}
          onCommitted={async () => {
            const successMessage = trackedJob.successMessage
            setTrackedJob(null)
            toast(successMessage, { tone: 'ok' })
            setDraftOrder(null)
            await load(true)
          }}
          onFailed={async (job) => {
            setTrackedJob(null)
            setJobError(job.error || 'RouterOS 同步失败')
            await load(true)
          }}
        />
      ) : meta?.activeJobs.length ? (
        <JobProgressLine job={meta.activeJobs[0]} label="正在同步流量规则到 RouterOS" />
      ) : null}

      {jobError ? (
        <Notice tone="err" title="RouterOS 同步失败">
          {jobError}
        </Notice>
      ) : null}

      {orderDirty ? (
        <div className="tr-order-bar" role="status">
          <div className="tr-order-bar-text">
            <Badge tone="accent">排序待应用</Badge>
            <span>规则顺序已调整，预览 RouterOS 变更并确认后生效。</span>
          </div>
          <div className="tr-order-bar-actions">
            <Button size="sm" disabled={reviewGenerating} onClick={() => setDraftOrder(null)}>
              撤销排序
            </Button>
            <Button
              size="sm"
              variant="primary"
              loading={reviewGenerating}
              onClick={() => void previewReorder(orderedRules.map((r) => r.id))}
            >
              预览并应用排序
            </Button>
          </div>
        </div>
      ) : null}

      <div className="tr-toolbar">
        <SegTabs<ActionFilter>
          ariaLabel="按动作筛选规则"
          value={actionFilter}
          onChange={setActionFilter}
          options={[
            { value: 'all', label: `全部 (${counts.all})` },
            { value: 'egress', label: `指定出口 (${counts.egress})` },
            { value: 'direct', label: `默认路由 (${counts.direct})` },
            { value: 'block', label: `阻断 (${counts.block})` },
          ]}
        />
        <div className="tr-toolbar-right">
          {actionFilter !== 'all' || search.trim() ? (
            <span className="tr-reorder-locked-hint">筛选时已暂停排序，切回「全部」可拖动调整顺序</span>
          ) : null}
          <SearchInput
            value={search}
            onChange={setSearch}
            placeholder="搜索规则名、来源、目标或出口"
            ariaLabel="搜索流量规则"
            width={240}
          />
        </div>
      </div>

      {orderedRules.length === 0 ? (
        <Card>
          <EmptyState
            icon="⑂"
            title="暂无流量规则"
            description="创建第一条规则，统一控制哪些客户端访问哪些域名/IP 或整个互联网时走指定出口、直连放行还是直接阻断。"
            actionLabel={writeBlocked ? undefined : '+ 新建第一条规则'}
            onAction={writeBlocked ? undefined : () => setEditorRule(null)}
          />
        </Card>
      ) : filteredRules.length === 0 ? (
        <Card>
          <EmptyState
            icon="⌕"
            title="没有匹配的流量规则"
            description="尝试清空搜索词或切换回「全部」筛选。"
            actionLabel="重置筛选"
            onAction={() => {
              setActionFilter('all')
              setSearch('')
            }}
          />
        </Card>
      ) : (
        <Card className="tr-table-card">
          <div className="tr-table-scroll">
            <table className="tr-table" aria-label="流量规则列表">
              <thead>
                <tr>
                  <th>顺序</th>
                  <th>规则名称</th>
                  <th>来源</th>
                  <th>目标</th>
                  <th>动作 / 出口</th>
                  <th>状态</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {filteredRules.map((rule) => {
                  const fullIndex = orderedRules.findIndex((item) => item.id === rule.id)
                  const action = ruleActionOf(rule)
                  const egress = rule.egressId ? egressByID.get(rule.egressId) : undefined
                  const status = trafficRuleStatus(rule, egress, desiredMismatch)
                  const isScheduled = rule.schedule?.mode === 'weekly'
                  const isRowBusy = busyId === rule.id
                  const rowClasses = [
                    'tr-row',
                    !rule.enabled ? 'tr-row-disabled' : '',
                    draggingId === rule.id ? 'tr-row-dragging' : '',
                    dropTarget?.id === rule.id && dropTarget.position === 'above' ? 'tr-row-drop-above' : '',
                    dropTarget?.id === rule.id && dropTarget.position === 'below' ? 'tr-row-drop-below' : '',
                  ]
                    .filter(Boolean)
                    .join(' ')

                  return (
                    <tr
                      key={rule.id}
                      className={rowClasses}
                      draggable={!reorderLocked}
                      onDragStart={(event) => handleDragStart(event, rule.id)}
                      onDragOver={(event) => handleDragOver(event, rule.id)}
                      onDrop={(event) => handleDrop(event, rule.id)}
                      onDragEnd={handleDragEnd}
                    >
                      <td className="tr-order-cell">
                        <div className="tr-order-controls">
                          <span
                            className={`tr-drag-handle${reorderLocked ? ' locked' : ''}`}
                            title={reorderLocked ? '筛选状态下已暂停拖拽排序' : '拖动调整命中顺序'}
                            aria-hidden="true"
                          >
                            ⠿
                          </span>
                          <span className="tr-rank-num">#{fullIndex + 1}</span>
                          <span className="tr-step-btns">
                            <button
                              type="button"
                              className="tr-step-btn"
                              aria-label={`上移规则 ${rule.name}`}
                              disabled={reorderLocked || fullIndex <= 0}
                              onClick={() => applyLocalReorder(fullIndex, fullIndex - 1)}
                            >
                              ▲
                            </button>
                            <button
                              type="button"
                              className="tr-step-btn"
                              aria-label={`下移规则 ${rule.name}`}
                              disabled={reorderLocked || fullIndex >= orderedRules.length - 1}
                              onClick={() => applyLocalReorder(fullIndex, fullIndex + 1)}
                            >
                              ▼
                            </button>
                          </span>
                        </div>
                      </td>

                      <td className="tr-name-cell">
                        <span className="tr-rule-title">{rule.name || rule.id}</span>
                        <div className="tr-rule-meta">
                          {isScheduled && rule.schedule ? (
                            <Tooltip
                              tip={
                                action === 'block'
                                  ? '按周定时阻断：窗口内立即切断现有与新建连接'
                                  : '按周定时生效：仅作用于窗口内的新建连接'
                              }
                            >
                              <span className="tr-meta-chip">⏱ {accessScheduleSummary(rule.schedule)}</span>
                            </Tooltip>
                          ) : null}
                          {rule.includeKeywordDomains ? <span className="tr-meta-chip">含关键词</span> : null}
                        </div>
                      </td>

                      <td>
                        <FlowPills nodes={ruleSourceNodes(rule, terminalByID)} />
                      </td>

                      <td>
                        <FlowPills nodes={ruleTargetNodes(rule, targetByID)} />
                      </td>

                      <td className="tr-action-cell">
                        {action === 'block' ? (
                          <div className="tr-action-stack">
                            <Badge tone="err">阻断 · Blackhole</Badge>
                          </div>
                        ) : action === 'direct' ? (
                          <div className="tr-action-stack">
                            <Badge tone="ok">默认路由 · 直连放行</Badge>
                          </div>
                        ) : (
                          <div className="tr-action-stack">
                            <Badge tone="accent">指定出口 · {egress?.name || '未知出口'}</Badge>
                            {egress
                              ? egressFamilyLines(egress).map((line) => (
                                  <span key={line} className="tr-egress-detail">
                                    {line}
                                  </span>
                                ))
                              : null}
                          </div>
                        )}
                      </td>

                      <td>
                        {rule.issues && rule.issues.length > 0 ? (
                          <Tooltip tip={rule.issues.join('；')}>
                            <span>
                              <Badge tone={status.tone} dot>
                                {status.label}
                              </Badge>
                            </span>
                          </Tooltip>
                        ) : (
                          <Badge tone={status.tone} dot>
                            {status.label}
                          </Badge>
                        )}
                      </td>

                      <td className="tr-ops-cell">
                        <div className="tr-ops-row">
                          <Toggle
                            checked={rule.enabled}
                            disabled={writeBlocked || Boolean(trackedJob) || isRowBusy || orderDirty}
                            label={`${rule.enabled ? '停用' : '启用'}规则 ${rule.name}`}
                            onChange={() => void toggleRule(rule)}
                          />
                          <Button
                            size="sm"
                            disabled={writeBlocked || Boolean(trackedJob) || orderDirty}
                            onClick={() => setEditorRule(rule)}
                          >
                            编辑
                          </Button>
                          <Button
                            size="sm"
                            variant="danger"
                            disabled={writeBlocked || Boolean(trackedJob) || orderDirty}
                            onClick={() => {
                              setDeleteRuleError(null)
                              setRuleDeleting(rule)
                            }}
                          >
                            删除
                          </Button>
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </Card>
      )}

      {overview && overview.egresses.length > 0 ? (
        <section className="tr-secondary-section">
          <details className="tr-disclosure">
            <summary>策略出口管理（{overview.egresses.length} 条出口线路）</summary>
            <div className="tr-disclosure-body">
              <div className="tr-egr-grid">
                {overview.egresses.map((egress) => {
                  const refs = egressRefCount.get(egress.id) ?? 0
                  const lines = egressFamilyLines(egress)
                  const isBusy = busyId === `egress:${egress.id}`
                  return (
                    <div key={egress.id} className="tr-egr-card">
                      <div className="tr-egr-card-head">
                        <strong>{egress.name}</strong>
                        <Badge tone={egress.pendingDeletion ? 'warn' : egress.enabled ? (egress.applied ? 'ok' : 'warn') : 'neutral'}>
                          {egress.pendingDeletion ? '待清理' : !egress.enabled ? '已停用' : egress.applied ? '已应用' : '待应用'}
                        </Badge>
                      </div>
                      <div className="tr-egr-card-meta">{lines.join(' / ') || '未配置地址族'}</div>
                      <div className="tr-egr-card-actions">
                        <span className="faint">被 {refs} 条规则引用</span>
                        <div className="tr-ops-row">
                          <Toggle
                            checked={egress.enabled}
                            disabled={writeBlocked || egress.pendingDeletion || Boolean(trackedJob) || isBusy}
                            label={`${egress.enabled ? '停用' : '启用'}出口 ${egress.name}`}
                            onChange={() => void handleToggleEgress(egress)}
                          />
                          <Button
                            size="sm"
                            variant="danger"
                            disabled={writeBlocked || egress.pendingDeletion || refs > 0 || Boolean(trackedJob) || isBusy}
                            onClick={() => void handleDeleteEgress(egress)}
                          >
                            删除
                          </Button>
                        </div>
                      </div>
                    </div>
                  )
                })}
              </div>
            </div>
          </details>
        </section>
      ) : null}

      {overview?.boundary ? (
        <section className="tr-secondary-section">
          <details className="tr-disclosure">
            <summary>规则匹配顺序与 RouterOS 技术边界说明</summary>
            <div className="tr-disclosure-body">
              <p className="tr-boundary-text">{overview.boundary}</p>
            </div>
          </details>
        </section>
      ) : null}

      {editorRule !== undefined && overview ? (
        <TrafficRuleModal
          deviceID={selectedDeviceId}
          rule={editorRule}
          context={overview}
          onClose={() => setEditorRule(undefined)}
          onApplied={async () => {
            setDraftOrder(null)
            await load(true)
          }}
        />
      ) : null}

      {reviewPlan ? (
        <PlanReviewModal
          open
          deviceID={selectedDeviceId}
          envelope={reviewPlan}
          onClose={() => setReviewPlan(null)}
          onRepreview={() =>
            orderDirty ? void previewReorder(orderedRules.map((r) => r.id)) : void openReview()
          }
          onApplied={async () => {
            setReviewPlan(null)
            setDraftOrder(null)
            await load(true)
          }}
        />
      ) : null}

      {internetPrompt ? (
        <InternetEgressModal
          candidates={internetPrompt.candidates}
          busy={reviewGenerating || Boolean(busyId)}
          onClose={() => setInternetPrompt(null)}
          onSubmit={handleInternetSubmit}
        />
      ) : null}

      {ruleDeleting ? (
        <Modal
          open
          onClose={() => {
            if (!busyId) setRuleDeleting(null)
          }}
          title={`删除流量规则「${ruleDeleting.name}」`}
          maxWidth={460}
          footer={
            <>
              <Button disabled={Boolean(busyId)} onClick={() => setRuleDeleting(null)}>
                取消
              </Button>
              <Button variant="danger" loading={busyId === ruleDeleting.id} onClick={() => void confirmDeleteRule()}>
                确认删除并同步
              </Button>
            </>
          }
        >
          {deleteRuleError ? <Notice tone="err">{deleteRuleError}</Notice> : null}
          <p className="pol-hint">
            删除后将立即同步清理该规则在 RouterOS 上对应的防火墙/分流条目，不会影响其他流量规则或共享目标库。
          </p>
        </Modal>
      ) : null}
    </div>
  )
}
