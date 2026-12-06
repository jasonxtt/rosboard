import { lazy, Suspense, type ComponentType, type LazyExoticComponent } from 'react'
import { Button, Card, EmptyState, Skeleton, ToastHost } from '../ui'
import { EmptyDevicePanel } from '../features/settings'
import { MobileNav } from './MobileNav'
import { ShellProvider } from './ShellProvider'
import { TopNav } from './TopNav'
import { useShell } from './useShell'
import { WarningBar } from './WarningBar'
import { DEVICE_SCOPED_VIEWS, MONITORING_ONLY_VIEWS, VIEW_TITLES, type View } from './views'

/**
 * Page registry — one lazy chunk per feature view. Real pages land in
 * slices 1–4 by replacing the stubs under web/src/pages/.
 */
const pageComponents: Record<View, LazyExoticComponent<ComponentType>> = {
  fleet: lazy(() => import('../pages/FleetPage')),
  overview: lazy(() => import('../pages/OverviewPage')),
  interfaces: lazy(() => import('../pages/InterfacesPage')),
  terminals: lazy(() => import('../pages/TerminalsPage')),
  protocols: lazy(() => import('../pages/ProtocolsPage')),
  policies: lazy(() => import('../pages/PoliciesPage')),
  dhcp: lazy(() => import('../pages/DhcpPage')),
  routes: lazy(() => import('../pages/RoutesPage')),
  resource: lazy(() => import('../pages/ResourcePage')),
  load: lazy(() => import('../pages/LoadPage')),
  'target-library': lazy(() => import('../pages/TargetLibraryPage')),
  'policy-routing': lazy(() => import('../pages/PolicyRoutingPage')),
  'access-control': lazy(() => import('../pages/AccessControlPage')),
  recognition: lazy(() => import('../pages/RecognitionPage')),
  containers: lazy(() => import('../pages/ContainersPage')),
  settings: lazy(() => import('../pages/SettingsPage')),
}

function PageFallback() {
  return (
    <div className="page">
      <Skeleton height={22} width="30%" />
      <Skeleton height={140} className="glass-skeleton" />
    </div>
  )
}

function ManagementOnlyNotice({ deviceName, view, navigate }: { deviceName: string; view: View; navigate: (next: View) => void }) {
  return (
    <div className="page">
      <header className="page-head">
        <h1>{VIEW_TITLES[view]}</h1>
        <span className="page-sub">{deviceName} · 仅管理模式</span>
      </header>
      <Card>
        <EmptyState
          icon="🛠"
          title={`「${deviceName}」未开启状态采集`}
          description="当前设备处于仅管理模式，不会进行后台实时监控轮询；你可以直接进行容器管理、策略路由、目标库或访问控制设置，或前往设备管理开启状态采集。"
          actionLabel="去设备管理开启采集"
          onAction={() => navigate('settings')}
        />
        <div className="mgmt-only-shortcuts">
          <Button size="sm" onClick={() => navigate('containers')}>
            容器管理
          </Button>
          <Button size="sm" onClick={() => navigate('policy-routing')}>
            策略路由
          </Button>
          <Button size="sm" onClick={() => navigate('access-control')}>
            访问控制
          </Button>
          <Button size="sm" onClick={() => navigate('target-library')}>
            目标库
          </Button>
        </div>
      </Card>
    </div>
  )
}

function ShellBody() {
  const { view, selectedDeviceId, devices, devicesLoading, navigate } = useShell()
  const Page = pageComponents[view]
  // Device-scoped views remount on device switch, resetting all page state (§12).
  const pageKey = DEVICE_SCOPED_VIEWS.has(view) ? `${view}:${selectedDeviceId}` : view
  const hasUsableDevice = devices.some((device) => device.enabled && !device.archived)
  const selectedDevice = devices.find((device) => device.id === selectedDeviceId)
  const showEmptyDevice = !devicesLoading && !hasUsableDevice && DEVICE_SCOPED_VIEWS.has(view)
  const showManagementOnly = !devicesLoading && Boolean(selectedDevice?.enabled && !selectedDevice.monitoringEnabled) && MONITORING_ONLY_VIEWS.has(view)
  return (
    <main className="shell-main">
      <Suspense fallback={<PageFallback />}>
        {showEmptyDevice ? (
          <EmptyDevicePanel onAdd={() => navigate('settings')} />
        ) : showManagementOnly && selectedDevice ? (
          <ManagementOnlyNotice deviceName={selectedDevice.name} view={view} navigate={navigate} />
        ) : (
          <Page key={pageKey} />
        )}
      </Suspense>
    </main>
  )
}

export function ShellApp() {
  return (
    <ShellProvider>
      <div className="shell">
        <TopNav />
        <WarningBar />
        <ShellBody />
        <MobileNav />
      </div>
      <ToastHost />
    </ShellProvider>
  )
}
