import { useMemo, useState } from 'react'
import { TrafficChart } from '../charts/TrafficChart'
import { describeSensor, formatBitRate, formatBytes, formatCount, formatRelativeTime, formatUptime, splitBitRate } from '../lib/format'
import type { ChartWindow, InterfaceStatus, Overview, Terminal, TerminalState } from '../lib/types'
import { useShell } from '../shell/useShell'
import { Badge, Button, Card, DataTable, EmptyState, GaugeRing, Glass, Icon, SegTabs, Skeleton, StatusDot, type IconName, type TableColumn } from '../ui'
import {
  useInterfaceList,
  useRealtimeOverview,
  useSettingsSummary,
  useTerminalList,
  useTrafficHistory,
} from '../features/monitoring/hooks'
import './interfaces.css'
import './overview.css'

const WINDOW_KEY = 'rosboard:ov-window'
const WINDOW_OPTIONS: Array<{ value: ChartWindow; label: string }> = [
  { value: '5m', label: '5m' },
  { value: '1h', label: '1h' },
  { value: '6h', label: '6h' },
  { value: '24h', label: '24h' },
]

function readWindow(): ChartWindow {
  try {
    const stored = window.sessionStorage.getItem(WINDOW_KEY)
    return stored === '5m' || stored === '1h' || stored === '6h' || stored === '24h' ? stored : '5m'
  } catch {
    return '5m'
  }
}

function persistWindow(value: ChartWindow) {
  try {
    window.sessionStorage.setItem(WINDOW_KEY, value)
  } catch {
    // storage unavailable — session-only preference
  }
}

/** Gauge gradient stops shift with load (§9.1: warn >80 / err >95). */
function gaugeTone(percent: number): { from?: string; to?: string } {
  if (percent > 95) return { from: 'var(--err)', to: 'var(--err)' }
  if (percent > 80) return { from: 'var(--warn)', to: 'var(--warn)' }
  return {}
}

/** Name heuristics → terminal icon (§9.1 active-terminal grid). */
function terminalIcon(name: string): IconName {
  const text = name.toLowerCase()
  if (/iphone|ipad|android|手机|平板/.test(text)) return 'phone'
  if (/macbook|laptop|thinkpad|notebook|笔记本/.test(text)) return 'laptop'
  if (/tv|电视|盒子|box/.test(text)) return 'tv'
  if (/nas|synology|群晖|server|服务器|存储/.test(text)) return 'server'
  if (/switch|ps5|ps4|xbox|game|游戏/.test(text)) return 'gamepad'
  if (/bot|扫地|机器人|vacuum|homepod|音箱/.test(text)) return 'speaker'
  if (/摄像|camera/.test(text)) return 'camera'
  return 'desktop'
}

const TERMINAL_STATE_TONE: Record<TerminalState, 'ok' | 'warn' | 'neutral'> = {
  online: 'ok',
  inactive: 'warn',
  offline: 'neutral',
}

function HeroSkeleton() {
  return (
    <div className="ov-hero-grid">
      <div className="glass ov-hero">
        <Skeleton height={14} width="46%" />
        <Skeleton height={44} width="58%" className="ov-skel-big" />
        <Skeleton height={19} width="72%" />
        <Skeleton height={150} className="ov-skel-chart" />
      </div>
      <div className="glass ov-side">
        <div className="ov-gauges">
          {[0, 1, 2].map((index) => (
            <Skeleton key={index} width={84} height={84} className="ov-skel-ring" />
          ))}
        </div>
        <Skeleton lines={4} height={14} />
      </div>
    </div>
  )
}

function Hero({
  overview,
  issueCount,
  deviceName,
  trafficWindow,
  onWindowChange,
}: {
  overview: Overview
  issueCount: number
  /** User-configured device name (面板设置 → 设备管理), preferred over RouterOS identity. */
  deviceName: string
  trafficWindow: ChartWindow
  onWindowChange: (next: ChartWindow) => void
}) {
  const down = splitBitRate(overview.downloadBps)
  const up = splitBitRate(overview.uploadBps)
  const states = overview.terminalStateCounts
  const terminalTotal = Math.max(0, states.online + states.inactive + states.offline)
  const protocols = overview.connectionProtocolCounts
  // The hero shows the name the user gave the device; RouterOS identity is
  // only a fallback. CSS caps it at half the hero width for the window picker.
  const identity = useMemo(() => {
    if (deviceName.trim()) return deviceName.trim()
    const parts = [overview.routerName.trim(), overview.boardName.trim()].filter(Boolean)
    const unique = parts.filter((part, index) => index === 0 || part !== parts[index - 1])
    return unique.join(' · ') || 'RouterOS 设备'
  }, [deviceName, overview.routerName, overview.boardName])
  return (
    <>
      <div className="ov-hero-status">
        <StatusDot tone={issueCount > 0 ? 'warn' : 'ok'} pulse={issueCount === 0} />
        <span className="ov-hero-device" title={identity}>
          {identity}
        </span>
        <span className="faint ov-hero-uptime">已运行 {formatUptime(overview.uptime)}</span>
        <SegTabs className="ov-hero-window" options={WINDOW_OPTIONS} value={trafficWindow} onChange={onWindowChange} ariaLabel="流量时间窗口" />
      </div>
      <div className="ov-big num">
        {down.value} <small>{down.unit} 下载</small>
      </div>
      <div className="ov-metrics">
        <span>
          上传
          <b className="num">
            {up.value} {up.unit}
          </b>
        </span>
        <span>
          在线终端
          <b className="num">
            {formatCount(states.online)} / {formatCount(terminalTotal)}
          </b>
        </span>
        <span>
          活动连接
          <b className="num">{formatCount(overview.connectionCount)}</b>
        </span>
        <span>
          TCP · UDP
          <b className="num">
            {formatCount(protocols.tcp)} · {formatCount(protocols.udp)}
          </b>
        </span>
      </div>
    </>
  )
}

function formatFrequency(mhz: string): string {
  const value = Number(mhz)
  if (!Number.isFinite(value) || value <= 0) return mhz.trim()
  return value >= 1000 ? `${(value / 1000).toFixed(1)} GHz` : `${Math.round(value)} MHz`
}

function cpuLine(overview: Overview): string {
  const model = overview.system.cpu.trim()
  const spec = [overview.system.cpuCount.trim() ? `${overview.system.cpuCount.trim()}核` : '', overview.system.cpuFrequency.trim() ? `@ ${formatFrequency(overview.system.cpuFrequency)}` : '']
    .filter(Boolean)
    .join(' ')
  // Spec first, model last: if the value ever truncates, the tail (model)
  // is the expendable part and remains available via the title tooltip.
  return [spec, model].filter(Boolean).join(' · ') || '-'
}

function capacityLine(usedBytes: number, totalBytes: number): string {
  if (totalBytes <= 0) return '-'
  return `${formatBytes(usedBytes)} / ${formatBytes(totalBytes)}`
}

function SidePanel({ overview, issueCount, collectSeconds }: { overview: Overview; issueCount: number; collectSeconds: number | null }) {
  // Dedupe identical platform/architecture (CHR reports the same string twice).
  const archParts = [overview.platform.trim(), overview.system.architectureName.trim()].filter(Boolean)
  const platformArch = archParts.filter((part, index) => index === 0 || part !== archParts[index - 1]).join(' · ')
  const trafficIf = overview.trafficInterfaces.join('、')
  const temperature =
    overview.healthSensors.find((sensor) => sensor.name === 'cpu-temperature') ?? overview.healthSensors.find((sensor) => sensor.name.includes('temperature'))
  const collectShort = `${collectSeconds ? `${collectSeconds}s` : '定时'} · ${formatRelativeTime(overview.updatedAt)}`
  return (
    <>
      <div className="ov-gauges">
        <GaugeRing percent={overview.cpuLoadPercent} label="CPU" from="#23D3EE" to="#6F9AF6" {...gaugeTone(overview.cpuLoadPercent)} />
        <GaugeRing percent={overview.memoryUsedPercent} label="内存" from="#24D3EE" to="#65E5BE" {...gaugeTone(overview.memoryUsedPercent)} />
        <GaugeRing percent={overview.storageUsedPercent} label="存储" from="#818CF8" to="#C0B3FC" {...gaugeTone(overview.storageUsedPercent)} />
      </div>
      <div className="ov-meta">
        <div className="ov-meta-col">
          <div className="kv">
            <span>ROS 版本</span>
            <b>{overview.version ? `v${overview.version}` : '-'}</b>
          </div>
          <div className="kv">
            <span>平台架构</span>
            <b title={platformArch}>{platformArch || '-'}</b>
          </div>
          <div className="kv">
            <span>CPU</span>
            <b title={cpuLine(overview)}>{cpuLine(overview)}</b>
          </div>
          <div className="kv">
            <span>运行时长</span>
            <b>{formatUptime(overview.uptime)}</b>
          </div>
          <div className="kv">
            <span>{temperature ? describeSensor(temperature).label : '硬件温度'}</span>
            <b>{temperature ? describeSensor(temperature).value : '无传感器'}</b>
          </div>
        </div>
        <div className="ov-meta-col">
          <div className="kv">
            <span>内存</span>
            <b>{capacityLine(overview.memoryUsedBytes, overview.memoryTotalBytes)}</b>
          </div>
          <div className="kv">
            <span>存储</span>
            <b>{capacityLine(overview.storageUsedBytes, overview.storageTotalBytes)}</b>
          </div>
          <div className="kv">
            <span>统计接口</span>
            <b title={trafficIf}>{trafficIf || '-'}</b>
          </div>
          <div className="kv">
            <span>告警数</span>
            <b className={issueCount > 0 ? 'ov-warn-text' : undefined}>{issueCount > 0 ? `${issueCount} 条` : '无'}</b>
          </div>
          <div className="kv">
            <span>采集</span>
            <b title={collectShort}>{collectShort}</b>
          </div>
        </div>
      </div>
    </>
  )
}

function TerminalCard({ terminal, onOpen }: { terminal: Terminal; onOpen: () => void }) {
  const name = terminal.displayName || terminal.autoName || terminal.macAddress || '未知终端'
  const address = terminal.primaryIpv4 || terminal.primaryIpv6 || terminal.macAddress || '-'
  const down = splitBitRate(terminal.currentDownloadBps)
  const up = splitBitRate(terminal.currentUploadBps)
  const busy = terminal.currentDownloadBps > 0 || terminal.currentUploadBps > 0
  return (
    <Card className="ov-term" onClick={onOpen}>
      <span className="ov-term-av" aria-hidden="true">
        <Icon name={terminalIcon(name)} size={18} />
      </span>
      <span className="ov-term-id">
        <b>
          <StatusDot tone={TERMINAL_STATE_TONE[terminal.state] ?? 'neutral'} />
          {name}
        </b>
        <small className="num">
          {address} · {formatCount(terminal.connectionCount)} 连接
        </small>
      </span>
      {busy ? (
        <span className="ov-term-rate num">
          <b>
            ↓ {down.value} <small>{down.unit}</small>
          </b>
          <small>
            ↑ {up.value} {up.unit}
          </small>
        </span>
      ) : (
        <span className="ov-term-rate ov-term-idle">空闲</span>
      )}
    </Card>
  )
}

const INTERFACE_STATE: Array<{ match: (row: InterfaceStatus) => boolean; tone: 'ok' | 'warn' | 'neutral'; label: string }> = [
  { match: (row) => row.running && !row.disabled, tone: 'ok', label: '在线' },
  { match: (row) => row.disabled, tone: 'neutral', label: '已禁用' },
  { match: () => true, tone: 'warn', label: '未连接' },
]

const RELATION_LABELS: Record<string, string> = {
  carrier: '承载',
  parent: '父接口',
  bridge: 'Bridge',
  member: '成员',
}

const CATEGORY_RANK: Record<string, number> = { physical: 0, logical: 1, system: 2 }

function interfaceBadge(row: InterfaceStatus) {
  const state = INTERFACE_STATE.find((candidate) => candidate.match(row)) ?? INTERFACE_STATE[INTERFACE_STATE.length - 1]
  return (
    <Badge tone={state.tone} dot>
      {state.label}
    </Badge>
  )
}

/* Full interfaces table — same column set as 接口监控 (InterfacesPage), all
   rows; row click jumps to the page for inline detail + history chart. */
const interfaceColumns: Array<TableColumn<InterfaceStatus>> = [
  {
    key: 'name',
    title: '名称',
    width: '16%',
    render: (row) => (
      <span className="interface-name-cell">
        <strong>{row.name}</strong>
        {row.relations.length ? (
          <span className="relation-chips">
            {row.relations.map((relation) => (
              <span key={`${relation.kind}-${relation.interface}`} className="relation-chip" title={`${RELATION_LABELS[relation.kind] ?? relation.kind}：${relation.interface}`}>
                {RELATION_LABELS[relation.kind] ?? relation.kind} · {relation.interface}
              </span>
            ))}
          </span>
        ) : null}
      </span>
    ),
  },
  { key: 'type', title: '类型', width: '8%', render: (row) => row.type || '-' },
  {
    key: 'address',
    title: '地址 / MAC',
    width: '18%',
    render: (row) => (
      <span className="interface-address-cell">
        <span className="num">{row.addresses.join(' / ') || '-'}</span>
        <small className="faint num">{row.macAddress || '-'}</small>
      </span>
    ),
  },
  { key: 'state', title: '状态', width: '8%', render: (row) => interfaceBadge(row) },
  {
    key: 'rates',
    title: '实时 ↓ / ↑',
    numeric: true,
    width: '14%',
    render: (row) => (
      <span className="interface-rates num">
        <span className="interface-rate-down">↓ {formatBitRate(row.currentRxBps)}</span>
        <span className="interface-rate-up">↑ {formatBitRate(row.currentTxBps)}</span>
      </span>
    ),
  },
  {
    key: 'totals',
    title: '累计 ↓ / ↑',
    numeric: true,
    width: '14%',
    render: (row) => (
      <span className="interface-rates num">
        <span>↓ {formatBytes(row.rxBytes)}</span>
        <span>↑ {formatBytes(row.txBytes)}</span>
      </span>
    ),
  },
  { key: 'mtu', title: 'MTU', numeric: true, width: '7%', render: (row) => <span className="num">{row.actualMtu || '-'}</span> },
  { key: 'linkDowns', title: '断链次数', numeric: true, width: '7%', render: (row) => <span className="num">{row.linkDowns}</span> },
  {
    key: 'errors',
    title: '错误 / 丢包',
    numeric: true,
    width: '8%',
    render: (row) => {
      const errors = row.rxErrors + row.txErrors
      const drops = row.rxDrops + row.txDrops
      return (
        <span className={`num ${errors + drops > 0 ? 'interface-errors-hot' : ''}`} title={`错误 ${errors} · 丢包 ${drops}`}>
          {errors} / {drops}
        </span>
      )
    },
  },
]

export default function OverviewPage() {
  const { selectedDeviceId, refreshMs, reloadNonce, alerts, warnings, devices, navigate } = useShell()
  const deviceId = selectedDeviceId
  const realtime = useRealtimeOverview(deviceId, refreshMs, reloadNonce)
  const terminals = useTerminalList(deviceId, refreshMs, reloadNonce)
  const interfaces = useInterfaceList(deviceId, refreshMs, reloadNonce)
  const [trafficWindow, setTrafficWindow] = useState<ChartWindow>(readWindow)
  const useOverviewChartSamples = trafficWindow === '5m'
  const traffic = useTrafficHistory(deviceId, trafficWindow, refreshMs, reloadNonce, !useOverviewChartSamples)
  const { summary } = useSettingsSummary(Boolean(deviceId))

  const issueCount = alerts.length + warnings.length
  const deviceName = devices.find((device) => device.id === deviceId)?.name ?? ''
  const overview = realtime.data
  const firstLoad = realtime.loading && !overview
  const pageError = realtime.error ?? terminals.error ?? interfaces.error ?? (useOverviewChartSamples ? null : traffic.error)
  const chartSamples = useOverviewChartSamples ? (overview?.chartSamples ?? []) : (traffic.data?.samples ?? [])

  const topTerminals = useMemo(
    () =>
      [...(terminals.data ?? [])]
        .sort((left, right) => right.currentDownloadBps + right.currentUploadBps - (left.currentDownloadBps + left.currentUploadBps))
        .slice(0, 8),
    [terminals.data],
  )
  const terminalTotal = terminals.data?.length ?? 0

  // Full interface list: physical → logical → system, busiest first inside
  // each group (mirrors 接口监控's grouping, minus its sortable headers).
  const allInterfaces = useMemo(
    () =>
      [...(interfaces.data ?? [])].sort((left, right) => {
        const rankDelta = (CATEGORY_RANK[left.category] ?? 9) - (CATEGORY_RANK[right.category] ?? 9)
        if (rankDelta !== 0) return rankDelta
        return right.currentRxBps + right.currentTxBps - (left.currentRxBps + left.currentTxBps)
      }),
    [interfaces.data],
  )

  const reloadAll = () => {
    realtime.reload()
    terminals.reload()
    interfaces.reload()
    if (!useOverviewChartSamples) traffic.reload()
  }

  const changeWindow = (next: ChartWindow) => {
    setTrafficWindow(next)
    persistWindow(next)
  }

  if (!deviceId) {
    return (
      <div className="page">
        <header className="page-head">
          <h1>系统概览</h1>
        </header>
        <Card>
          <EmptyState
            icon="router"
            title="还没有可用设备"
            description="添加一台 RouterOS 设备后，这里会展示它的实时概览。"
            actionLabel="去添加设备"
            onAction={() => navigate('settings')}
          />
        </Card>
      </div>
    )
  }

  return (
    <div className="page">
      <header className="page-head">
        <h1>系统概览</h1>
        <span className="page-sub">{overview ? `${overview.routerName || '当前设备'} 的实时运行状态` : '当前设备的实时运行状态'}</span>
      </header>

      {pageError && overview ? (
        <p className="ov-error" role="alert">
          <span>刷新失败：{pageError}（显示的是最近一次成功的数据）</span>
          <Button size="sm" onClick={reloadAll}>
            重试
          </Button>
        </p>
      ) : null}

      {firstLoad ? (
        <HeroSkeleton />
      ) : !overview ? (
        <div className="ov-hero-grid">
          <div className="glass ov-hero">
            <EmptyState
              icon="alert"
              title="暂时无法读取设备状态"
              description={realtime.error ?? '设备可能离线，请稍后重试。'}
              actionLabel="重试"
              onAction={reloadAll}
            />
          </div>
          <div className="glass ov-side">
            <Skeleton lines={4} height={14} />
          </div>
        </div>
      ) : (
        <div className="ov-hero-grid">
          <Glass className="ov-hero">
            <Hero overview={overview} issueCount={issueCount} deviceName={deviceName} trafficWindow={trafficWindow} onWindowChange={changeWindow} />
            <div className="ov-chart">
              <TrafficChart
                samples={chartSamples}
                window={trafficWindow}
                height={180}
                className="ov-chart-bleed"
                ariaLabel="实时流量曲线"
              />
            </div>
          </Glass>
          <Glass className="ov-side">
            <SidePanel overview={overview} issueCount={issueCount} collectSeconds={summary?.realtimePollIntervalSeconds ?? null} />
          </Glass>
        </div>
      )}

      <div className="section-head">
        <h2>活跃终端</h2>
        <span className="section-sub">按实时速率排序</span>
        {terminalTotal > 0 ? (
          <button type="button" className="section-link" onClick={() => navigate('terminals')}>
            查看全部 {formatCount(terminalTotal)} 台 →
          </button>
        ) : null}
      </div>
      {terminals.loading && !terminals.data ? (
        <div className="ov-terms">
          {Array.from({ length: 4 }, (_, index) => (
            <div className="glass ov-term" key={index}>
              <Skeleton width={40} height={40} />
              <Skeleton lines={2} height={12} />
            </div>
          ))}
        </div>
      ) : topTerminals.length === 0 ? (
        <Card>
          <EmptyState icon="router" title="暂无终端" description="还没有识别到任何终端，等待采集器完成一次扫描。" />
        </Card>
      ) : (
        <div className="ov-terms">
          {topTerminals.map((terminal) => (
            <TerminalCard key={terminal.id} terminal={terminal} onOpen={() => navigate('terminals')} />
          ))}
        </div>
      )}

      <Card
        title="接口状态"
        className="ov-if-card"
        sub={interfaces.data ? `全部 ${interfaces.data.length} 个接口 · 与接口监控一致` : '与接口监控一致'}
        actions={
          <button type="button" className="link-button" onClick={() => navigate('interfaces')}>
            展开详情 →
          </button>
        }
      >
        <DataTable
          columns={interfaceColumns}
          rows={allInterfaces}
          rowKey={(row) => row.name}
          loading={interfaces.loading && !interfaces.data}
          emptyTitle="暂无接口数据"
          emptyDescription="等待首次采集完成后展示接口状态。"
          onRowClick={() => navigate('interfaces')}
          ariaLabel="接口状态表"
        />
      </Card>
    </div>
  )
}
