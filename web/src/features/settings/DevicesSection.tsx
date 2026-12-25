import { useState } from 'react'
import { Button, Card, EmptyState, Field, Icon, Input, Modal, toast } from '../../ui'
import { errorMessage } from '../../lib/api'
import { useShell } from '../../shell/useShell'
import { deleteDevice, reorderDevices, updateDevice, type MutationResult, type RouterOSCleanup, type SettingsDevice, type SettingsResponse } from './api'
import type { RestartingActionState } from './hooks'
import { consumePendingCleanup, storePendingCleanup } from './prefs'
import { CleanupCard } from './CleanupCard'
import { DeviceList } from './DeviceList'
import { ManualAddWizard } from './ManualAddWizard'
import { QuickOnboardingWizard } from './QuickOnboardingWizard'

type DevicesSectionProps = {
  settings: SettingsResponse
  restartGate: RestartingActionState
  onChanged: () => void
}

type EditorMode = { kind: 'list' } | { kind: 'choice' } | { kind: 'quick' } | { kind: 'manual' } | { kind: 'edit'; device: SettingsDevice }

/** Restart progress banner (§9.4: shown only when a fallback restart is actually triggered). */
export function RestartingBanner({ gate }: { gate: RestartingActionState }) {
  if (!gate.restarting) return null
  return (
    <div className="restart-banner" role="status" aria-live="polite">
      <span className="restart-banner-dot" aria-hidden="true" />
      {gate.offline ? '面板已断开，正在等待恢复…' : '已保存，等待面板重启…'}
    </div>
  )
}

/**
 * 设备管理 section: device rows (drag reorder, collection toggle, edit, delete)
 * plus the two add entries (快速接入 wizard / 手动添加 form).
 */
export function DevicesSection({ settings, restartGate, onChanged }: DevicesSectionProps) {
  const { devices: statuses, requestReload } = useShell()
  const [mode, setMode] = useState<EditorMode>({ kind: 'list' })
  const [cleanup, setCleanup] = useState<RouterOSCleanup | null>(() => consumePendingCleanup())
  const [deleteTarget, setDeleteTarget] = useState<SettingsDevice | null>(null)
  const [deleteInput, setDeleteInput] = useState('')
  const [deleting, setDeleting] = useState(false)
  const [deleteError, setDeleteError] = useState<string | null>(null)
  const [actionError, setActionError] = useState<string | null>(null)

  const active = settings.devices.filter((device) => !device.archived)

  const notifyChanged = () => {
    onChanged()
    requestReload()
  }

  const handleReorder = async (deviceIds: string[]) => {
    setActionError(null)
    try {
      await restartGate.run(() => reorderDevices(deviceIds), notifyChanged)
      toast('设备顺序已更新')
    } catch (error) {
      setActionError(errorMessage(error, '设备排序保存失败'))
    }
  }

  const handleToggle = async (device: SettingsDevice) => {
    setActionError(null)
    const currentlyCollecting = device.enabled && device.monitoringEnabled
    const nextMonitoring = !currentlyCollecting
    try {
      await restartGate.run(
        () =>
          updateDevice(device.id, {
            name: device.name,
            // Turning collection off switches to management-only mode while
            // keeping the device enabled for containers, policy routing, etc.
            enabled: true,
            monitoringEnabled: nextMonitoring,
            scheme: device.scheme,
            host: device.host,
            port: device.port,
            username: device.username,
            // Blank password keeps the stored credential (prepareDevice).
            password: '',
            trafficInterfaces: device.trafficInterfaces,
            // Send the persisted scope config verbatim: a legacy manual
            // selection must survive a simple collection toggle.
            trafficScope: device.trafficScope,
            terminalCidrs: device.terminalCidrs,
            terminalScope: device.terminalScope,
            deferRestart: false,
          }),
        () => {
          notifyChanged()
          toast(nextMonitoring ? `已为「${device.name}」开启状态采集` : `「${device.name}」已切换为仅管理模式`)
        },
      )
    } catch (error) {
      setActionError(errorMessage(error, nextMonitoring ? '开启状态采集失败' : '关闭状态采集失败'))
    }
  }

  const openDelete = (device: SettingsDevice) => {
    setDeleteTarget(device)
    setDeleteInput('')
    setDeleteError(null)
  }

  const confirmDelete = async () => {
    if (!deleteTarget || deleteInput.trim() !== deleteTarget.name) return
    const targetName = deleteTarget.name
    setDeleting(true)
    setDeleteError(null)
    let returnedCleanup: RouterOSCleanup | null = null
    try {
      await restartGate.run(async (): Promise<MutationResult> => {
        const result = await deleteDevice(deleteTarget.id, deleteInput.trim())
        if (result.cleanup) {
          returnedCleanup = result.cleanup
          if (result.restarting) storePendingCleanup(result.cleanup)
        }
        return result
      }, () => {
        notifyChanged()
        if (returnedCleanup) setCleanup(returnedCleanup)
        toast(`设备「${targetName}」已删除`)
      })
      setDeleteTarget(null)
      setDeleteInput('')
      setDeleting(false)
      setMode({ kind: 'list' })
    } catch (error) {
      setDeleteError(errorMessage(error, '删除设备失败'))
      setDeleting(false)
    }
  }

  const savedVia = (action: () => Promise<MutationResult>) =>
    restartGate.run(action, () => {
      notifyChanged()
      setMode({ kind: 'list' })
      toast('设备配置已生效')
    })

  if (mode.kind === 'edit') {
    return (
      <Card
        title={`编辑设备 · ${mode.device.name}`}
        sub={`${mode.device.host}:${mode.device.port}`}
        actions={
          <Button size="sm" disabled={restartGate.waiting} onClick={() => setMode({ kind: 'list' })}>
            返回设备列表
          </Button>
        }
      >
        <ManualAddWizard
          key={mode.device.id}
          device={mode.device}
          busy={restartGate.waiting}
          onSaved={savedVia}
          onCancelEdit={() => setMode({ kind: 'list' })}
          onDelete={openDelete}
        />
        {renderDeleteModal()}
      </Card>
    )
  }

  if (mode.kind === 'quick' || mode.kind === 'manual') {
    return (
      <Card
        title={mode.kind === 'quick' ? '快速接入' : '手动添加'}
        sub={mode.kind === 'quick' ? '脚本自动创建受限专用账号' : '使用现有 RouterOS 账号，保存前自动检测'}
        actions={
          <Button size="sm" disabled={restartGate.waiting} onClick={() => setMode(active.length ? { kind: 'list' } : { kind: 'choice' })}>
            返回
          </Button>
        }
      >
        {mode.kind === 'quick' ? <QuickOnboardingWizard busy={restartGate.waiting} onSaved={savedVia} /> : <ManualAddWizard busy={restartGate.waiting} onSaved={savedVia} />}
      </Card>
    )
  }

  if (mode.kind === 'choice') {
    return (
      <Card
        title="添加 RouterOS 设备"
        sub="选择接入方式"
        actions={
          active.length ? (
            <Button size="sm" onClick={() => setMode({ kind: 'list' })}>
              返回设备列表
            </Button>
          ) : undefined
        }
      >
        <div className="add-choice-grid">
          <button type="button" className="add-choice" onClick={() => setMode({ kind: 'quick' })}>
            <span className="add-choice-icon" aria-hidden="true">
              <Icon name="zap" size={18} />
            </span>
            <strong>快速接入（推荐）</strong>
            <small>生成一段脚本，在 RouterOS 执行后自动创建受限账号并完成接入，无需手动填写密码。</small>
          </button>
          <button type="button" className="add-choice" onClick={() => setMode({ kind: 'manual' })}>
            <span className="add-choice-icon" aria-hidden="true">
              <Icon name="edit" size={18} />
            </span>
            <strong>手动添加</strong>
            <small>使用已有的 RouterOS REST 账号；保存前自动检测连接与 LAN/WAN 范围。</small>
          </button>
        </div>
      </Card>
    )
  }

  return (
    <Card
      title="设备管理"
      sub={`${active.length} 台设备`}
      actions={
        <Button size="sm" variant="primary" disabled={restartGate.waiting} onClick={() => setMode({ kind: 'choice' })}>
          ＋ 添加设备
        </Button>
      }
    >
      {cleanup ? <CleanupCard cleanup={cleanup} onClose={() => setCleanup(null)} /> : null}
      {actionError ? (
        <p className="form-error" role="alert">
          {actionError}
        </p>
      ) : null}
      {active.length ? (
        <>
          <p className="faint device-list-hint">拖动 ⠿ 可调整顺序；关闭「状态采集」后设备进入仅管理模式，容器管理与策略路由仍可正常使用。</p>
          <DeviceList
            devices={active}
            statuses={statuses}
            busy={restartGate.waiting}
            onEdit={(device) => setMode({ kind: 'edit', device })}
            onToggle={(device) => void handleToggle(device)}
            onDelete={openDelete}
            onReorder={(deviceIds) => void handleReorder(deviceIds)}
          />
        </>
      ) : (
        <EmptyState
          icon="router"
          title="尚未添加 RouterOS 设备"
          description="支持脚本快速接入或手动填写账号，保存前自动检测连接与范围。"
          actionLabel="添加 RouterOS 设备"
          onAction={() => setMode({ kind: 'choice' })}
        />
      )}
      {renderDeleteModal()}
    </Card>
  )

  function renderDeleteModal() {
    return (
      <Modal
        open={deleteTarget !== null}
        persistent
        onClose={deleting ? () => undefined : () => setDeleteTarget(null)}
        title="删除设备"
      >
        {deleteTarget ? (
          <div className="purge-confirm">
            <p>
              将永久删除设备「<strong>{deleteTarget.name}</strong>」及其全部采集历史与本地策略配置，此操作无法撤销。
              {deleteTarget.cleanupAvailable ? ' 删除后会提供 RouterOS 专用账号清理脚本，供你在 RouterOS 上一键清理。' : ''}
            </p>
            <Field label={`输入设备名称「${deleteTarget.name}」以确认`}>
              <Input value={deleteInput} onChange={setDeleteInput} placeholder={deleteTarget.name} autoFocus />
            </Field>
            {deleteError ? (
              <p className="form-error" role="alert">
                {deleteError}
              </p>
            ) : null}
            <div className="verify-actions">
              <Button disabled={deleting} onClick={() => setDeleteTarget(null)}>
                取消
              </Button>
              <Button
                variant="danger"
                disabled={deleteInput.trim() !== deleteTarget.name || restartGate.waiting}
                loading={deleting}
                onClick={() => void confirmDelete()}
              >
                {deleting ? '正在删除…' : '确认删除'}
              </Button>
            </div>
          </div>
        ) : null}
      </Modal>
    )
  }
}
