import { Component, type ReactNode } from 'react'
import { isPageLoadError } from '../lib/pageLoadError'
import { Card, EmptyState } from '../ui'

const RELOADED_AT_KEY = 'rosboard.pageReloadedAt'
const RELOAD_GUARD_MS = 30_000

/**
 * Keeps a failing page from blanking the whole panel. After an upgrade an open
 * tab still asks for the previous build's page files, so that case reloads
 * itself once to pick up the new build.
 */
export class PageBoundary extends Component<{ children: ReactNode }, { error: unknown }> {
  state = { error: null }

  static getDerivedStateFromError(error: unknown) {
    return { error: error ?? new Error('unknown') }
  }

  componentDidCatch(error: unknown) {
    if (!isPageLoadError(error)) return
    const last = Number(sessionStorage.getItem(RELOADED_AT_KEY))
    if (Date.now() - last < RELOAD_GUARD_MS) return
    sessionStorage.setItem(RELOADED_AT_KEY, String(Date.now()))
    window.location.reload()
  }

  render() {
    if (!this.state.error) return this.props.children
    const loadFailed = isPageLoadError(this.state.error)
    return (
      <div className="page">
        <Card>
          <EmptyState
            icon="alert"
            title={loadFailed ? '页面文件加载失败' : '这个页面出错了'}
            description={loadFailed ? '面板可能刚刚升级，或暂时无法连接。重新加载即可恢复。' : '其他页面不受影响。重新加载后仍出现时，请在设置中导出诊断报告。'}
            actionLabel="重新加载"
            onAction={() => window.location.reload()}
          />
        </Card>
      </div>
    )
  }
}
