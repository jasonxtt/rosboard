import type { IconName } from '../ui/Icon'

/** Top-level views. State-based switching — no router library. */
export type View =
  | 'fleet'
  | 'overview'
  | 'interfaces'
  | 'terminals'
  | 'policies'
  | 'dhcp'
  | 'routes'
  | 'resource'
  | 'load'
  | 'target-library'
  | 'traffic-rules'
  | 'policy-routing'
  | 'access-control'
  | 'containers'
  | 'settings'

export const VIEW_TITLES: Record<View, string> = {
  fleet: '仪表台',
  overview: '系统概览',
  interfaces: '接口监控',
  terminals: '终端监控',
  policies: '策略统计',
  dhcp: 'DHCP',
  routes: '路由 / 分流',
  resource: '资源监控',
  load: '负载历史',
  'target-library': '目标库',
  'traffic-rules': '流量规则',
  'policy-routing': '流量规则',
  'access-control': '流量规则',
  containers: '容器管理',
  settings: '面板设置',
}

/** Legacy view IDs redirected to unified 「流量规则」. */
export const LEGACY_REDIRECT_VIEWS: ReadonlySet<View> = new Set(['policy-routing', 'access-control'])

export function canonicalView(view: View): View {
  return LEGACY_REDIRECT_VIEWS.has(view) ? 'traffic-rules' : view
}

/** Top-level pill nav (§6): direct entries + two grouped flyout menus. */
export const TOP_LEVEL_NAV: View[] = ['fleet', 'overview']

export type NavGroup = 'monitor' | 'host'

export const NAV_GROUPS: Array<{ key: NavGroup; label: string; items: View[] }> = [
  {
    key: 'monitor',
    label: '状态监控',
    items: ['interfaces', 'terminals', 'policies', 'dhcp', 'routes', 'resource', 'load'],
  },
  {
    key: 'host',
    label: '主机设置',
    items: ['traffic-rules', 'containers'],
  },
]

/** Flyout item metadata: icon + one-line description (mega popover / mobile drawer). */
export const NAV_ITEM_META: Partial<Record<View, { icon: IconName; desc: string }>> = {
  interfaces: { icon: 'arrows', desc: '链路状态、实时速率与趋势' },
  terminals: { icon: 'laptop', desc: '在线终端、连接与流量明细' },
  policies: { icon: 'list', desc: 'RouterOS 队列与标记计数' },
  dhcp: { icon: 'server', desc: '地址池用量与租约' },
  routes: { icon: 'split', desc: '路由表与分流命中情况' },
  resource: { icon: 'cpu', desc: 'CPU、内存、硬件与 IRQ' },
  load: { icon: 'chart', desc: '多时间窗的系统负载曲线' },
  'target-library': { icon: 'target', desc: '域名 / IP 列表，供规则引用' },
  'traffic-rules': { icon: 'shield', desc: '分流出口、直连放行与访问阻断' },
  containers: { icon: 'box', desc: '容器状态、镜像与单页配置' },
}

/** Group that contains a view, if any (drives parent-pill active state). */
export function navGroupOf(view: View): NavGroup | null {
  const normalized = canonicalView(view)
  for (const group of NAV_GROUPS) if (group.items.includes(normalized)) return group.key
  return null
}

/** Views whose data belongs to the selected device; they remount on switch. */
export const DEVICE_SCOPED_VIEWS: ReadonlySet<View> = new Set([
  'overview',
  'interfaces',
  'terminals',
  'policies',
  'dhcp',
  'routes',
  'resource',
  'load',
  'target-library',
  'traffic-rules',
  'policy-routing',
  'access-control',
  'containers',
])

/** Views that require background monitoring/collection on the selected device. */
export const MONITORING_ONLY_VIEWS: ReadonlySet<View> = new Set([
  'overview',
  'interfaces',
  'terminals',
  'policies',
  'dhcp',
  'routes',
  'resource',
  'load',
])

const ALL_VIEWS = Object.keys(VIEW_TITLES) as View[]

/**
 * Hash routing (`#/<view>`, terminal detail `#/terminals/<id>`): parse the
 * view segment; invalid or empty hashes return null (caller falls back to
 * the landing view). Sub-paths (e.g. the terminal id) are owned by the page.
 */
export function viewFromHash(hash: string): View | null {
  const head = hash.replace(/^#\/?/, '').split('/')[0]
  if (!(ALL_VIEWS as string[]).includes(head)) return null
  return canonicalView(head as View)
}

export function hashForView(view: View): string {
  return `#/${canonicalView(view)}`
}
