import { useCallback, useMemo, useState } from 'react'
import { errorMessage } from '../lib/api'
import { usePolling } from '../shell/usePolling'
import { useShell } from '../shell/useShell'
import { Badge } from '../ui/Badge'
import { ActionIcon } from '../ui/ActionIcon'
import { Button } from '../ui/Button'
import { Card } from '../ui/Card'
import { DataTable } from '../ui/DataTable'
import type { TableColumn } from '../ui/DataTable'
import { EmptyState } from '../ui/EmptyState'
import { Modal } from '../ui/Modal'
import { Skeleton } from '../ui/Skeleton'
import { Toggle } from '../ui/Toggle'
import { Tooltip } from '../ui/Tooltip'
import { toast } from '../ui/toastStore'
import {
  deleteRoutingRule,
  fetchRoutingContext,
  generatePolicyPlan,
  saveRoutingRule,
  type Egress,
  type PlanEnvelope,
  type PolicyTerminal,
  type RoutingRule,
  type TargetList,
  type TrafficIngressScope,
} from '../features/policy/canonical'
import {
  jobIdOf,
  mutationPartialStateOf,
  parsePolicyOverviewMeta,
  type PolicyOverviewMeta,
} from '../features/policy/api'
import { JobProgress, JobProgressLine } from '../features/policy/ui/JobProgress'
import { Notice } from '../features/policy/ui/Notice'
import { PlanReviewModal } from '../features/policy/ui/PlanReview'
import { RoutingRuleWizard } from '../features/policy/ui/RoutingRuleWizard'
import { routingRuleStatus } from '../features/policy/ui/ruleStatus'
import { targetCountCap } from '../features/policy/ui/labels'
import type { FlowNode } from '../ui/FlowNodes'
import { FlowPills } from '../ui/FlowNodes'
import '../features/policy/policy.css'
import './PolicyRoutingPage.css'

type RoutingContext = {
  egresses: Egress[]
  rules: RoutingRule[]
  targetLists: TargetList[]
  terminals: PolicyTerminal[]
  trafficIngress: TrafficIngressScope
}

type TrackedJob = { id: string; label: string; successMessage: string }

function ruleSourceNodes(rule: RoutingRule, terminalByID: Map<string, PolicyTerminal>): FlowNode[] {
  const { subject } = rule
  if (rule.sourceScope?.kind === 'interface') {
    const names = Array.from(new Set([...(rule.sourceScope.interfaceLists ?? []), ...(rule.sourceScope.interfaces ?? []), ...(rule.sourceScope.name ? [rule.sourceScope.name] : [])]))
    const nodes: FlowNode[] = names.map((name) => ({ label: name }))
    const exclusions = rule.sourceScope.excludePrefixes ?? []
    for (const prefix of exclusions.slice(0, 3)) nodes.push({ label: `排除 ${prefix}` })
    if (exclusions.length > 3) nodes.push({ label: `排除 +${exclusions.length - 3}` })
    return nodes.length ? nodes : [{ label: '未选择接口' }]
  }
  if (rule.sourceScope?.kind === 'interface-list') return [{ label: rule.sourceScope.name || '未命名' }]
  if (rule.sourceScope?.kind === 'all') return [{ label: '全部来源（安全门延后）' }]
  if (rule.sourceScope?.kind === 'ip' || (!rule.sourceScope && subject.mode === 'selected' && subject.prefixes.length > 0 && subject.members.length === 0)) {
    const nodes: FlowNode[] = subject.prefixes.map((prefix) => ({ label: prefix }))
    return nodes.length ? nodes : [{ label: '未选择来源' }]
  }
  if (subject.mode === 'all') return [{ label: '全部终端' }]
  const names = subject.members.map((member) => terminalByID.get(member.terminalId)?.displayName || member.terminalId)
  const nodes: FlowNode[] = []
  if (subject.mode === 'excluded') {
    nodes.push({ label: '全部终端' })
    if (names.length) nodes.push({ label: `排除 ${names.length} 台` })
  } else {
    for (const name of names.slice(0, 3)) nodes.push({ label: name })
    if (names.length > 3) nodes.push({ label: `+${names.length - 3} 台` })
  }
  for (const prefix of subject.prefixes.slice(0, 3)) nodes.push({ label: prefix })
  if (subject.prefixes.length > 3) nodes.push({ label: `+${subject.prefixes.length - 3} 个网段` })
  if (!nodes.length) nodes.push({ label: '未选择来源' })
  return nodes
}

function ruleTargetNodes(rule: RoutingRule, targetByID: Map<string, TargetList>): FlowNode[] {
  if (!rule.targetListIds.length) return [{ label: '整个互联网' }]
  return rule.targetListIds.map((id) => {
    const target = targetByID.get(id)
    if (target) return { label: target.name, cap: targetCountCap(target) }
    const preset = /^preset:([^:]+):(domain|ip)$/.exec(id)
    if (preset) return { label: `应用预设 · ${preset[1]}` }
    return { label: '未知目标库' }
  })
}

/** 出口列主文案：每个启用的协议族一行（IPv4 在前），相同出口描述自动合并去重。 */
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

export default function PolicyRoutingPage() {
  const { selectedDeviceId, reloadNonce } = useShell()
  const [context, setContext] = useState<RoutingContext | null>(null)
  const [meta, setMeta] = useState<PolicyOverviewMeta | null>(null)
  const [initialLoading, setInitialLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [trackedJob, setTrackedJob] = useState<TrackedJob | null>(null)
  const [jobError, setJobError] = useState<string | null>(null)
  const [busyId, setBusyId] = useState('')
  const [wizard, setWizard] = useState<RoutingRule | null | undefined>(undefined)
  const [ruleDeleting, setRuleDeleting] = useState<RoutingRule | null>(null)
  const [deleteRuleError, setDeleteRuleError] = useState<string | null>(null)
  const [reviewPlan, setReviewPlan] = useState<PlanEnvelope | null>(null)
  const [reviewGenerating, setReviewGenerating] = useState(false)

  const load = useCallback(
    async (silent: boolean) => {
      if (!selectedDeviceId) return
      try {
        let nextMeta: PolicyOverviewMeta | null = null
        const nextContext = await fetchRoutingContext(selectedDeviceId, (overview) => { nextMeta = parsePolicyOverviewMeta(overview) })
        setContext(nextContext)
        setMeta(nextMeta)
        setLoadError(null)
      } catch (error) {
        if (!silent) setLoadError(errorMessage(error, '策略路由读取失败'))
      } finally {
        setInitialLoading(false)
      }
    },
    [selectedDeviceId],
  )

  // Background refreshes would compete with the open editor's own requests.
  usePolling(() => { if (wizard === undefined) void load(true) }, 5000, [load, reloadNonce])

  const egressByID = useMemo(() => new Map((context?.egresses ?? []).map((egress) => [egress.id, egress])), [context])
  const targetByID = useMemo(() => new Map((context?.targetLists ?? []).map((target) => [target.id, target])), [context])
  const terminalByID = useMemo(() => new Map((context?.terminals ?? []).map((terminal) => [terminal.id, terminal])), [context])

  const writeBlocked = Boolean(meta && !meta.account.writeAccess)
  const dirtyEgresses = useMemo(() => (context?.egresses ?? []).filter((egress) => egress.pendingDeletion || !egress.applied), [context])
  // 全局 desired revision 未落到 RouterOS（overview.applied === false）——
  // 典型来源：快捷启停/删除已写 desired 但自动 apply 失败。此时任何规则
  // 都不能显示「已应用」，且必须提供审查并应用恢复入口（P1-2）。
  const desiredMismatch = meta != null && !meta.applied

  const openReview = useCallback(async () => {
    if (!selectedDeviceId || !context || reviewGenerating) return
    setReviewGenerating(true)
    try {
      const envelope = await generatePolicyPlan(selectedDeviceId, context.egresses.length ? 'structural' : 'initial')
      if (!envelope.plan.operations.length && !envelope.plan.blockers.length) {
        toast('没有需要应用的变更', { tone: 'ok' })
        return
      }
      setReviewPlan(envelope)
    } catch (error) {
      toast(errorMessage(error, '变更计划生成失败'), { tone: 'err' })
    } finally {
      setReviewGenerating(false)
    }
  }, [selectedDeviceId, context, reviewGenerating])

  const trackJob = (result: { jobId?: string; job?: { id: string } }, label: string, successMessage: string): boolean => {
    const id = jobIdOf(result)
    if (!id) return false
    setJobError(null)
    setTrackedJob({ id, label, successMessage })
    return true
  }

  const toggleRule = async (rule: RoutingRule) => {
    if (busyId) return
    setBusyId(rule.id)
    try {
      const result = await saveRoutingRule(selectedDeviceId, { ...rule, enabled: !rule.enabled })
      if (!trackJob(result, rule.enabled ? `正在停用「${rule.name}」` : `正在启用「${rule.name}」`, rule.enabled ? '规则已停用' : '规则已启用')) {
        toast(rule.enabled ? '规则已停用' : '规则已启用')
        await load(true)
      }
    } catch (error) {
      // desiredSaved=true：规则已写入目标配置但自动 apply 失败——不是保存失败，
      // 引导用户走「审查并应用」恢复，而不是以为操作没生效。
      if (mutationPartialStateOf(error).desiredSaved) {
        toast('规则已保存，但应用失败；请在「审查并应用」中恢复', { tone: 'err' })
        await load(true)
      } else {
        toast(errorMessage(error, '规则状态更新失败'), { tone: 'err' })
      }
    } finally {
      setBusyId('')
    }
  }

  const confirmDeleteRule = async () => {
    const rule = ruleDeleting
    if (!rule || busyId) return
    setBusyId(rule.id)
    setDeleteRuleError(null)
    try {
      const result = await deleteRoutingRule(selectedDeviceId, rule.id, rule.revision)
      if (!trackJob(result, `正在删除「${rule.name}」`, '规则已删除')) {
        toast('规则已删除')
        await load(true)
      }
      setRuleDeleting(null)
    } catch (error) {
      const partial = mutationPartialStateOf(error)
      if (partial.deleted && partial.desiredSaved) {
        // 规则已从目标配置删除，只是应用失败——不能让用户以为删除没生效再点一次。
        setRuleDeleting(null)
        setJobError('规则已从配置中删除，但应用失败；请在「审查并应用」中恢复')
        await load(true)
      } else {
        setDeleteRuleError(errorMessage(error, '规则删除失败'))
      }
    } finally {
      setBusyId('')
    }
  }

  if (initialLoading && !context) {
    return (
      <div className="page pol-page pol-routing-page">
        <header className="pol-header-bar">
          <div className="pol-header-main">
            <div className="pol-title-row">
              <h1>策略路由</h1>
            </div>
            <p className="pol-header-sub">谁 → 访问什么 → 走哪条线路</p>
          </div>
        </header>
        <Card>
          <Skeleton lines={6} height={14} />
        </Card>
      </div>
    )
  }

  if (!context) {
    return (
      <div className="page pol-page pol-routing-page">
        <header className="pol-header-bar">
          <div className="pol-header-main">
            <div className="pol-title-row">
              <h1>策略路由</h1>
            </div>
            <p className="pol-header-sub">谁 → 访问什么 → 走哪条线路</p>
          </div>
        </header>
        <Card>
          <Notice tone="err" title="策略路由读取失败">
            {loadError ?? '无法读取策略路由配置。'}
          </Notice>
          <Button variant="primary" onClick={() => void load(false)}>
            重试
          </Button>
        </Card>
      </div>
    )
  }

  const overviewJobs = meta?.activeJobs ?? []
  const sortedRules = [...context.rules].sort((left, right) => left.priority - right.priority || left.name.localeCompare(right.name, 'zh-Hans-CN'))

  const ruleColumns: Array<TableColumn<RoutingRule>> = [
    {
      key: 'name',
      title: '名称',
      width: '120px',
      render: (rule) => (
        <div className="pol-cell-stack">
          <span className="pol-rule-name">{rule.name}</span>
          <span className="pol-rule-sub">修订 {rule.revision}</span>
        </div>
      ),
    },
    {
      key: 'priority',
      title: '优先级',
      numeric: true,
      width: '72px',
      className: 'col-hide-sm',
      render: (rule) => <span className="pol-priority-num">{rule.priority}</span>,
    },
    {
      key: 'source',
      title: '来源',
      width: '180px',
      className: 'col-hide-sm',
      render: (rule) => <FlowPills nodes={ruleSourceNodes(rule, terminalByID)} />,
    },
    {
      key: 'target',
      title: '目标',
      render: (rule) => <FlowPills nodes={ruleTargetNodes(rule, targetByID)} />,
    },
    {
      key: 'egress',
      title: '出口',
      width: '160px',
      className: 'col-hide-sm',
      render: (rule) => {
        const egress = egressByID.get(rule.egressId)
        if (!egress) return <span className="pol-cell-err">出口缺失</span>
        const lines = egressFamilyLines(egress)
        return (
          <Tooltip tip={egress.name}>
            <div className="pol-cell-stack">
              {(lines.length ? lines : [egress.name]).map((line, index) => (
                <span key={index} className="pol-rule-egress">
                  {line}
                </span>
              ))}
            </div>
          </Tooltip>
        )
      },
    },
    {
      key: 'status',
      title: '状态',
      width: '96px',
      render: (rule) => {
        const status = routingRuleStatus(rule, egressByID.get(rule.egressId), desiredMismatch)
        const pending = status.label === '待应用'
        return (
          <div className="pol-status-stack">
            <Badge tone={status.tone}>{status.label}</Badge>
            {pending ? (
              <button type="button" className="pol-review-link" disabled={reviewGenerating || writeBlocked} onClick={() => void openReview()}>
                {reviewGenerating ? '正在生成计划…' : '审查并应用 →'}
              </button>
            ) : null}
          </div>
        )
      },
    },
    {
      key: 'enabled',
      title: '启用',
      width: '68px',
      className: 'col-hide-sm',
      render: (rule) => (
        <Toggle checked={rule.enabled} disabled={busyId === rule.id} onChange={() => void toggleRule(rule)} label={rule.enabled ? '停用规则' : '启用规则'} />
      ),
    },
    {
      key: 'actions',
      title: '操作',
      width: '88px',
      render: (rule) => (
        <span className="pol-row-actions">
          <button type="button" className="icon-btn" aria-label="编辑" title="编辑" disabled={busyId === rule.id} onClick={() => setWizard(rule)}>
            <ActionIcon name="edit" />
          </button>
          <button
            type="button"
            className="icon-btn"
            aria-label="删除"
            title="删除"
            disabled={busyId === rule.id}
            onClick={() => {
              setDeleteRuleError(null)
              setRuleDeleting(rule)
            }}
          >
            <ActionIcon name="delete" />
          </button>
        </span>
      ),
    },
  ]

  const ruleRowClass = (rule: RoutingRule): string | undefined => {
    const status = routingRuleStatus(rule, egressByID.get(rule.egressId), desiredMismatch)
    const classes = [rule.enabled ? '' : 'pol-row-disabled', status.label === '待应用' ? 'pol-row-pending' : ''].filter(Boolean)
    return classes.length ? classes.join(' ') : undefined
  }

  return (
    <div className="page pol-page pol-routing-page">
      <header className="pol-header-bar">
        <div className="pol-header-main">
          <div className="pol-title-row">
            <h1>策略路由</h1>
            <span className="pol-rule-count-pill">
              {context.rules.length ? `${context.rules.length} 条规则 · 按优先级排列` : '未配置分流规则'}
            </span>
          </div>
          <p className="pol-header-sub">谁 → 访问什么 → 走哪条线路</p>
        </div>
        <div className="pol-header-actions">
          <Button variant="primary" disabled={writeBlocked} onClick={() => setWizard(null)}>
            ＋ 新建规则
          </Button>
        </div>
      </header>

      {meta && meta.deviceEnabled && !meta.monitoringEnabled ? (
        <Notice tone="info" title="当前设备处于仅管理模式">
          未开启后台状态采集：策略规则与出口配置均可正常下发；若按「指定终端」配置规则，终端列表为打开页面时按需从 RouterOS 读取，不会在后台自动跟踪终端 IP 变化（建议动态终端配合静态 DHCP 或固定 IP / 网段使用）。
        </Notice>
      ) : null}
      {meta?.setupState === 'write_access_required' ? (
        <Notice tone="err" title="RouterOS 账号只有只读权限">
          账号「{meta.account.username || '未知'}」当前为只读{meta.account.group ? `（用户组 ${meta.account.group}）` : ''}
          。请在「面板设置 → 设备管理」中把 rosboard 使用的 RouterOS 账号换成具备写入权限的账号（write 或 full 用户组），否则出口与规则无法保存。
        </Notice>
      ) : null}
      {meta && (meta.setupState === 'manager_unavailable' || meta.setupState === 'runtime_unavailable') ? (
        <Notice tone="warn" title="策略运行时不可用">
          {meta.account.error || '策略管理器或设备运行时未就绪，配置变更暂时无法应用到 RouterOS。'}
        </Notice>
      ) : null}
      {meta?.health.mutationPaused ? (
        <Notice tone="warn" title="变更执行已暂停">
          {meta.health.pauseReason || '存在需要人工处理的任务，新的变更不会写入 RouterOS。'}
        </Notice>
      ) : null}
      {meta?.health.state === 'degraded' && !meta.health.mutationPaused ? (
        <Notice tone="warn" title="上一次应用存在问题">
          {meta.health.pauseReason || '最近一次 RouterOS 应用任务失败了，新的应用会重试。'}
        </Notice>
      ) : null}

      {trackedJob ? (
        <Card>
          <JobProgress
            deviceID={selectedDeviceId}
            domain="policy"
            jobId={trackedJob.id}
            label={trackedJob.label}
            onCommitted={(job) => {
              toast(trackedJob.successMessage)
              if (job.warnings?.length) setJobError(job.warnings.map((warning) => warning.reason).join('；'))
              setTrackedJob(null)
              void load(true)
            }}
            onFailed={(job) => {
              setTrackedJob(null)
              setJobError(job.error || 'RouterOS 应用失败')
            }}
          />
        </Card>
      ) : (
        overviewJobs.map((job) => (
          <Card key={job.id}>
            <JobProgressLine job={job} />
          </Card>
        ))
      )}
      {jobError ? (
        <Notice tone="err" title="应用失败" action={
          <button type="button" className="link-button" onClick={() => setJobError(null)}>
            知道了
          </button>
        }>
          {jobError}
        </Notice>
      ) : null}

      {dirtyEgresses.length > 0 || desiredMismatch ? (
        <Notice tone="warn" title="有变更待应用" action={
          <button type="button" className="link-button" disabled={reviewGenerating || writeBlocked} onClick={() => void openReview()}>
            {reviewGenerating ? '正在生成计划…' : '审查并应用 →'}
          </button>
        }>
          {dirtyEgresses.length > 0
            ? `有 ${dirtyEgresses.length} 项出口变更尚未应用到 RouterOS，分流规则会在变更应用后生效。`
            : '有规则变更已保存但尚未应用到 RouterOS，实际分流仍以旧配置运行。'}
        </Notice>
      ) : null}

      {context.rules.length ? (
        <Card className="pol-rule-table">
          <DataTable
            ariaLabel="分流规则列表"
            columns={ruleColumns}
            rows={sortedRules}
            rowKey={(rule) => rule.id}
            rowClassName={ruleRowClass}
            emptyTitle="还没有分流规则"
            emptyDescription="把来源、访问目标和出口组合成一条规则，生成可审阅的 RouterOS 变更计划后再应用。"
          />
        </Card>
      ) : (
        <Card>
          <EmptyState
            icon="🔀"
            title="还没有分流规则"
            description="把来源、访问目标和出口组合成一条规则，生成可审阅的 RouterOS 变更计划后再应用。"
            actionLabel={writeBlocked ? undefined : '＋ 新建规则'}
            onAction={writeBlocked ? undefined : () => setWizard(null)}
          />
        </Card>
      )}

      {wizard !== undefined ? (
        <RoutingRuleWizard
          deviceID={selectedDeviceId}
          context={{ egresses: context.egresses, targetLists: context.targetLists, terminals: context.terminals, trafficIngress: context.trafficIngress }}
          rule={wizard}
          onClose={() => setWizard(undefined)}
          onSaved={async () => {
            setWizard(undefined)
            toast(wizard ? '规则已更新并应用' : '规则已创建并应用')
            await load(true)
          }}
        />
      ) : null}

      {ruleDeleting ? (
        <Modal
          open
          onClose={() => setRuleDeleting(null)}
          title="删除分流规则"
          footer={
            <>
              <Button onClick={() => setRuleDeleting(null)}>取消</Button>
              <Button variant="danger" loading={busyId === ruleDeleting.id} onClick={() => void confirmDeleteRule()}>
                删除
              </Button>
            </>
          }
        >
          {deleteRuleError ? <Notice tone="err">{deleteRuleError}</Notice> : null}
          <p className="muted">
            确定删除「{ruleDeleting.name}」？删除后会生成变更计划并清理对应的 RouterOS 规则。
          </p>
        </Modal>
      ) : null}

      <PlanReviewModal
        open={Boolean(reviewPlan)}
        deviceID={selectedDeviceId}
        envelope={reviewPlan}
        onClose={() => setReviewPlan(null)}
        onApplied={async () => {
          setReviewPlan(null)
          toast('变更已应用到 RouterOS')
          await load(true)
        }}
        onRepreview={async () => {
          setReviewPlan(null)
          await openReview()
        }}
      />
    </div>
  )
}
