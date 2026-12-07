import { useEffect, useRef, useState } from 'react'
import { errorMessage } from '../../lib/api'
import { uploadImage } from './api'
import type { ImageArchive } from './types'

export function ImageUpload({
  deviceId,
  enabled,
  archives = [],
  simulated = false,
  archiveFile,
  onUploaded,
  onBusy,
}: {
  deviceId: string
  enabled: boolean
  archives?: ImageArchive[]
  simulated?: boolean
  archiveFile: string
  onUploaded: (archive: ImageArchive) => void
  onBusy: (busy: boolean) => void
}) {
  const [error, setError] = useState(''),
    [busy, setBusy] = useState(false),
    [archive, setArchive] = useState<ImageArchive | null>(null),
    [dragging, setDragging] = useState(false)
  const lifetime = useRef<{ active: boolean; controller?: AbortController }>({
    active: true,
  })
  const busyCallback = useRef(onBusy)
  busyCallback.current = onBusy
  useEffect(() => {
    const current = lifetime.current
    current.active = true
    return () => {
      current.active = false
      current.controller?.abort()
      busyCallback.current(false)
    }
  }, [])
  const upload = async (file: File) => {
    setError('')
    if (!file.name.toLowerCase().endsWith('.tar') || file.size > 2 ** 30) {
      setError('请选择不超过 1 GiB 的 Docker-save .tar 镜像归档')
      return
    }
    const controller = new AbortController()
    lifetime.current.controller = controller
    setBusy(true)
    onBusy(true)
    try {
      const result = await uploadImage(deviceId, file, controller.signal)
      if (lifetime.current.active) {
        setArchive(result)
        onUploaded(result)
      }
    } catch (e) {
      if (lifetime.current.active) setError(errorMessage(e))
    } finally {
      if (lifetime.current.active) {
        setBusy(false)
        onBusy(false)
      }
    }
  }
  return (
    <div className="ct-image-upload">
      {archives.length > 0 && (
        <label className="ct-field">
          <span>选择已上传镜像</span>
          <select
            aria-label="选择已上传镜像"
            disabled={!enabled || busy}
            value={archive?.id || ''}
            onChange={(event) => {
              const selected = archives.find((item) => item.id === event.target.value)
              if (selected) {
                setArchive(selected)
                setError('')
                onUploaded(selected)
              }
            }}
          >
            <option value="">选择设备上已校验的镜像归档</option>
            {archives.map((item) => (
              <option key={item.id} value={item.id}>
                {item.reference} · {item.name}
              </option>
            ))}
          </select>
        </label>
      )}
      <div className="ct-field">
        <span>本地镜像归档 *</span>
        <label
          className={`ct-dropzone${dragging ? ' is-dragging' : ''}${!enabled || busy ? ' is-disabled' : ''}`}
          onDragOver={(e) => {
            e.preventDefault()
            if (enabled && !busy) setDragging(true)
          }}
          onDragLeave={() => setDragging(false)}
          onDrop={(e) => {
            e.preventDefault()
            setDragging(false)
            const file = e.dataTransfer.files[0]
            if (file && enabled && !busy) void upload(file)
          }}
        >
          <input
            type="file"
            accept=".tar"
            className="ct-dropzone-input"
            disabled={!enabled || busy}
            onChange={(e) => {
              const file = e.target.files?.[0]
              e.target.value = ''
              if (file) void upload(file)
            }}
          />
          <span className="ct-dropzone-title">拖拽 .tar 镜像归档到此处</span>
          <span>或点击选择文件</span>
        </label>
        <small>
          使用 docker save 或 podman save --format docker-archive 导出单个 Linux
          镜像。支持 .tar，最大 1 GiB；架构需与设备一致。
        </small>
      </div>
      {!enabled && (
        <p className="ct-notice">
          真实镜像上传尚未启用。可在模拟预览中验证上传、校验及创建流程。
        </p>
      )}
      {busy && <p role="status">正在上传并校验镜像归档…</p>}
      {error && (
        <p role="alert" className="ct-error">
          {error}
        </p>
      )}
      {archive && (
        <div className="ct-notice">
          <strong>{archive.reference}</strong>
          <p>
            {archive.architecture} · {(archive.bytes / 2 ** 20).toFixed(1)} MiB
            · {archive.name}
          </p>
          <small>{simulated ? '校验完成 · 仅模拟传输至 RouterOS，归档内容不保留' : '上传完成 · RouterOS 文件大小和 SHA-256 校验一致'}</small>
        </div>
      )}
      {archiveFile && (
        <small>
          RouterOS 镜像路径：<code>{archiveFile}</code>
        </small>
      )}
    </div>
  )
}
