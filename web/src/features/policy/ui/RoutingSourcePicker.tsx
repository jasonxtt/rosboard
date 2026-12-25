import { Icon } from '../../../ui/Icon'
import { useState, type ReactNode } from 'react'
import { Textarea } from '../../../ui/inputs'
import { Notice } from './Notice'
import { SubjectSelector } from './SubjectSelector'
import { parseSourcePrefixLines, type RoutingInterfaceSource } from '../source'
import type { PolicyDiscovery, PolicySourceSelectors, PolicyTerminal, RoutingSourceKind, Subject, TrafficIngressScope } from '../canonical'

export type RoutingSourceSelectionKind = RoutingSourceKind | 'legacy'

type RoutingSourcePickerProps = {
  sourceKind: RoutingSourceSelectionKind
  interfaceSource: RoutingInterfaceSource
  excludeText: string
  ipText: string
  sourceSelectors: PolicySourceSelectors | null
  sourceSelectorError: string | null
  discovery: PolicyDiscovery | null
  trafficIngress: TrafficIngressScope
  subject: Subject
  terminals: PolicyTerminal[]
  busy: boolean
  /** 统一流量规则允许「全部内网客户端 (all)」来源类型 */
  allowAll?: boolean
  onKindChange: (kind: RoutingSourceSelectionKind) => void
  onInterfaceSource: (next: RoutingInterfaceSource) => void
  onExcludeText: (text: string) => void
  onIpText: (text: string) => void
  onIngress: (candidate: PolicyDiscovery['trafficIngress'][number]) => void
  onSubject: (subject: Subject) => void
}

const kindLabels: Partial<Record<RoutingSourceSelectionKind, string>> = {
  all: '全部内网客户端',
  interface: '指定接口',
  device: '指定终端',
  ip: '指定 IP / 网段',
}

function factWarning(warnings: string[]): string | null {
  return warnings.length ? warnings.slice(0, 2).join('；') : null
}

export function RoutingSourcePicker({ sourceKind, interfaceSource, excludeText, ipText, sourceSelectors, sourceSelectorError, discovery, trafficIngress, subject, terminals, busy, allowAll = false, onKindChange, onInterfaceSource, onExcludeText, onIpText, onIngress, onSubject }: RoutingSourcePickerProps) {
  const selectedLists = new Set(trafficIngress.interfaceLists)
  const sourceFactNotice = sourceKind === 'interface' && sourceSelectors && !sourceSelectors.available
    ? sourceSelectors.reason || '无法读取 RouterOS 接口事实；请刷新后重试。'
    : sourceKind === 'interface' && sourceSelectors && sourceSelectors.factStatus === 'partial'
      ? '部分 RouterOS selector 事实暂不可用；已返回的事实仍可选择，apply 时会再次 fresh preflight。'
      : null
  const availableKinds: RoutingSourceKind[] = allowAll ? ['all', 'interface', 'device', 'ip'] : ['interface', 'device', 'ip']

  return <section className="pol-section">
    <h4 className="pol-section-title">匹配来源（谁的流量）</h4>
    {sourceKind === 'legacy' ? <>
      <p className="pol-hint">这是旧规则的兼容编辑模式，保留原有 Subject + TrafficIngress 语义；也可以点击下方按钮切换到新版来源类型。</p>
      {allowAll ? <div className="pol-choice-list pol-choice-row" role="radiogroup" aria-label="切换来源类型">
        {availableKinds.map((kind) => <label key={kind} className="pol-choice">
          <input type="radio" checked={false} disabled={busy} onChange={() => onKindChange(kind)} />
          <span><strong>切换为{kindLabels[kind]}</strong></span>
        </label>)}
      </div> : null}
      <LegacyIngressPicker discovery={discovery} trafficIngress={trafficIngress} selectedLists={selectedLists} subject={subject} busy={busy} onIngress={onIngress} />
      <SubjectSelector terminals={terminals} value={subject} allowExcluded excludedDisabled={!hasTrafficIngress(trafficIngress)} requireObservedAddress onChange={onSubject} />
    </> : <>
      <div className="pol-choice-list pol-choice-row" role="radiogroup" aria-label="来源范围类型">
        {availableKinds.map((kind) => <label key={kind} className={`pol-choice${sourceKind === kind ? ' pol-choice-active' : ''}`}>
          <input type="radio" checked={sourceKind === kind} disabled={busy} onChange={() => onKindChange(kind)} />
          <span><strong>{kindLabels[kind]}</strong><small>{sourceKindDescription(kind)}</small></span>
        </label>)}
      </div>
      {sourceKind === 'interface' && sourceSelectorError ? <Notice tone="warn" title="RouterOS 来源事实读取失败">{sourceSelectorError}</Notice> : null}
      {sourceFactNotice ? <Notice tone="warn" title="来源事实状态">{sourceFactNotice}</Notice> : null}
      {sourceKind === 'interface' && sourceSelectors?.warnings.length ? <p className="pol-hint">推荐分析：{factWarning(sourceSelectors.warnings)}</p> : null}
      {sourceKind === 'all' ? <>
        <p className="pol-hint">自动匹配设备监控发现的全部可信内网客户端网段（IPv4/IPv6），不会扩大到外部接口。</p>
        <label className="pol-prefix-field">
          <span className="field-label">排除以下来源 IP / CIDR（可选）</span>
          <Textarea rows={3} value={excludeText} disabled={busy} onChange={onExcludeText} placeholder={'10.0.0.10\n10.0.0.100-10.0.0.199\nfd86::/64'} ariaLabel="排除的来源 IP 或 CIDR" />
          <small className="faint">每行一个 IPv4、IPv6、CIDR 或 IP 段（如 10.0.0.100-10.0.0.199）；命中排除列表的客户端不适用本规则。</small>
        </label>
      </> : null}
      {sourceKind === 'interface' ? <>
        <InterfaceMultiSelect title="RouterOS 接口" selected={interfaceSource.interfaces} items={sourceSelectors?.interfaces ?? []} busy={busy} onToggle={(name) => onInterfaceSource({ ...interfaceSource, interfaces: toggleName(interfaceSource.interfaces, name) })} />
        <InterfaceListMultiSelect title="RouterOS 接口列表" selected={interfaceSource.interfaceLists} items={sourceSelectors?.interfaceLists ?? []} busy={busy} onToggle={(name) => onInterfaceSource({ ...interfaceSource, interfaceLists: toggleName(interfaceSource.interfaceLists, name) })} />
        <label className="pol-prefix-field">
          <span className="field-label">排除以下来源 IP / CIDR（可选）</span>
          <Textarea rows={3} value={excludeText} disabled={busy} onChange={onExcludeText} placeholder={'10.0.0.10\n10.0.0.0/24\n10.0.0.100-10.0.0.199\nfd86::/64'} ariaLabel="排除的来源 IP 或 CIDR" />
          <small className="faint">仅「指定接口」可用；每行一个 IPv4、IPv6、CIDR 或 IP 段（如 10.0.0.100-10.0.0.199，保存时自动拆成 CIDR）。命中所选接口但来源地址在排除列表中的流量不匹配本规则。</small>
        </label>
      </> : null}
      {sourceKind === 'device' ? <SubjectSelector terminals={terminals} value={subject} selectedOnly requireObservedAddress onChange={onSubject} /> : null}
      {sourceKind === 'ip' ? <label className="pol-prefix-field">
        <span className="field-label">来源 IP / CIDR</span>
        <Textarea rows={4} value={ipText} disabled={busy} onChange={onIpText} placeholder={'10.0.0.10\n10.0.0.0/24\n10.0.0.100-10.0.0.199\nfd86::/64'} ariaLabel="来源 IP 或 CIDR" />
        <small className="faint">每行一个 IPv4、IPv6、CIDR 或 IP 段（如 10.0.0.100-10.0.0.199，保存时自动拆成 CIDR），可回车换行；后端会按地址族严格校验。当前共 {parseSourcePrefixLines(ipText).length} 条。</small>
      </label> : null}
    </>}
  </section>
}

function toggleName(values: string[], name: string): string[] {
  return values.includes(name) ? values.filter((value) => value !== name) : [...values, name]
}

function sourceKindDescription(kind: RoutingSourceKind): string {
  switch (kind) {
    case 'all': return '匹配所有局域网客户端网段，可按 IP/CIDR 排除例外设备。'
    case 'interface': return '匹配从所选接口或接口列表进入的流量，可再排除个别地址。'
    case 'device': return '勾选已识别终端（支持 MAC 自动跟随 IP 变化或固定地址）。'
    case 'ip': return '直接匹配指定来源 IP、CIDR 网段或 IP 区间。'
    default: return ''
  }
}

function hasTrafficIngress(scope: TrafficIngressScope) {
  return scope.interfaceLists.length + scope.interfaces.length > 0
}

function LegacyIngressPicker({ discovery, trafficIngress, selectedLists, subject, busy, onIngress }: { discovery: PolicyDiscovery | null; trafficIngress: TrafficIngressScope; selectedLists: Set<string>; subject: Subject; busy: boolean; onIngress: (candidate: PolicyDiscovery['trafficIngress'][number]) => void }) {
  const kindLabel: Record<string, string> = { 'interface-list': '接口列表', bridge: 'Bridge', vlan: 'VLAN', wireguard: 'WireGuard', vpn: 'VPN', tunnel: '隧道', physical: '物理接口' }
  return <>
    <p className="pol-hint">旧规则入口兼容层：仅用于保留已有 Subject + ingress 语义；推荐分析缺失不会改变已保存的旧 matcher。</p>
    <div className="pol-choice-list">
      {(discovery?.trafficIngress ?? []).map((candidate) => {
        const selected = candidate.kind === 'interface-list' ? trafficIngress.interfaceLists.includes(candidate.name) : trafficIngress.interfaces.includes(candidate.name)
        const covered = candidate.kind !== 'interface-list' && candidate.coveredBy.some((name) => selectedLists.has(name))
        return <label key={`${candidate.kind}:${candidate.name}`} className={`pol-choice${selected || covered ? ' pol-choice-active' : ''}${covered ? ' pol-choice-disabled' : ''}`}>
          <input type="checkbox" checked={selected || covered} disabled={covered || busy} onChange={() => onIngress(candidate)} />
          <span><strong>{candidate.name}</strong><small>{kindLabel[candidate.kind] ?? candidate.kind}{candidate.addresses.length ? ` · ${candidate.addresses.join(', ')}` : ''}{candidate.reason ? ` · ${candidate.reason}` : ''}</small></span>
        </label>
      })}
      {discovery && !discovery.trafficIngress.length ? <p className="pol-hint">没有发现旧版入口推荐；已保存的旧入口仍按原有 matcher 语义保留，创建新规则请使用 typed source。</p> : null}
    </div>
    {(subject.mode === 'all' || subject.mode === 'excluded') && !hasTrafficIngress(trafficIngress) ? <Notice tone="warn">旧规则的全部/排除来源仍需要保留有效 TrafficIngress。</Notice> : null}
  </>
}

/** Recommended (and already selected) rows stay visible; the rest fold behind an arrow toggle. */
function FoldedChoices<T extends { name: string; recommended?: boolean }>({ items, selected, noun, render }: { items: T[]; selected: string[]; noun: string; render: (item: T) => ReactNode }) {
  const primary = items.filter((item) => item.recommended || selected.includes(item.name))
  const extras = items.filter((item) => !primary.includes(item))
  const [open, setOpen] = useState(false)
  const expanded = open || primary.length === 0
  return <>
    {primary.map(render)}
    {extras.length ? <>
      {primary.length ? <button type="button" className="pol-more-toggle" aria-expanded={expanded} onClick={() => setOpen(!expanded)}>
        <Icon name="chevronDown" size={14} className={expanded ? 'icon-flip' : undefined} />其他{noun}（{extras.length}）
      </button> : null}
      {expanded ? extras.map(render) : null}
    </> : null}
  </>
}

function InterfaceMultiSelect({ title, selected, items, busy, onToggle }: { title: string; selected: string[]; items: PolicySourceSelectors['interfaces']; busy: boolean; onToggle: (name: string) => void }) {
  return <div className="pol-choice-list"><h5 className="pol-section-subtitle">{title}</h5><FoldedChoices items={items} selected={selected} noun="接口" render={(item) => <label key={item.name} className={`pol-choice${selected.includes(item.name) ? ' pol-choice-active' : ''}`}>
    <input type="checkbox" checked={selected.includes(item.name)} disabled={busy} onChange={() => onToggle(item.name)} />
    <span><strong>{item.name}</strong><small>{item.kind || item.type || 'interface'}{item.recommended ? ' · 推荐' : ' · 非推荐但可选'}{item.reason ? ` · ${item.reason}` : ''}</small>{item.warnings.map((warning) => <small key={warning} className="faint">⚠ {warning}</small>)}</span>
  </label>} />{!items.length ? <p className="pol-hint">暂无 RouterOS 接口事实；请刷新后重试。</p> : null}</div>
}

function InterfaceListMultiSelect({ title, selected, items, busy, onToggle }: { title: string; selected: string[]; items: PolicySourceSelectors['interfaceLists']; busy: boolean; onToggle: (name: string) => void }) {
  return <div className="pol-choice-list"><h5 className="pol-section-subtitle">{title}</h5><FoldedChoices items={items} selected={selected} noun="接口列表" render={(item) => <label key={item.name} className={`pol-choice${selected.includes(item.name) ? ' pol-choice-active' : ''}`}>
    <input type="checkbox" checked={selected.includes(item.name)} disabled={busy} onChange={() => onToggle(item.name)} />
    <span><strong>{item.name}</strong><small>接口列表{item.recommended ? ' · 推荐' : ' · 非推荐但可选'}{item.reason ? ` · ${item.reason}` : ''}</small>{item.warnings.map((warning) => <small key={warning} className="faint">⚠ {warning}</small>)}</span>
  </label>} />{!items.length ? <p className="pol-hint">暂无 RouterOS 接口列表事实；请刷新后重试。</p> : null}</div>
}
