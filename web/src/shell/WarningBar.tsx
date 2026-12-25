import { useState } from 'react'
import { formatDateTime } from '../lib/format'
import { Icon } from '../ui/Icon'
import { useShell } from './useShell'

/**
 * Strip under the topnav (§6): red while the selected device is unreachable,
 * so old numbers are never read as live ones; amber for collector warnings.
 */
export function WarningBar() {
  const { warnings, devices, selectedDeviceId } = useShell()
  const [expanded, setExpanded] = useState(false)
  const device = devices.find((item) => item.id === selectedDeviceId)
  const offline = Boolean(device?.monitoringEnabled && !device.healthy)
  const lines = offline
    ? [`「${device!.name}」已离线。${device!.error ?? ''}${device!.updatedAt ? `页面显示的是 ${formatDateTime(device!.updatedAt)} 的数据。` : ''}`, ...warnings]
    : warnings
  if (lines.length === 0) return null
  return (
    <button type="button" className={offline ? 'warnbar warnbar-err' : 'warnbar'} onClick={() => setExpanded((value) => !value)} aria-expanded={expanded}>
      <Icon name="alert" className="warnbar-icon" />
      <span className="warnbar-text">
        {expanded ? lines.map((line) => <span key={line} className="warnbar-line">{line}</span>) : lines[0]}
      </span>
      {lines.length > 1 ? <span className="warnbar-more">{expanded ? '收起' : `还有 ${lines.length - 1} 条`}</span> : null}
    </button>
  )
}
