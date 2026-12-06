import assert from 'node:assert/strict'
import { after, beforeEach, test } from 'node:test'
import { JSDOM } from 'jsdom'
import React, { act, useEffect } from 'react'
import { createRoot } from 'react-dom/client'
import type { ShellContextValue } from '../src/shell/shellContext.ts'

const dom = new JSDOM('<!doctype html><html><body><div id="root"></div></body></html>', { url: 'http://localhost/' })
const matchMediaStub = () => ({
  matches: false,
  addEventListener() {},
  removeEventListener() {},
  addListener() {},
  removeListener() {},
})
Object.defineProperty(dom.window, 'matchMedia', { value: matchMediaStub })

// Minimal canvas/ResizeObserver stubs so uPlot inside TrafficChart mounts cleanly in JSDOM.
class StubResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
class StubPath2D {
  moveTo() {}
  lineTo() {}
  closePath() {}
  rect() {}
}
const stubCanvasCtx = {
  font: '',
  fillStyle: '',
  strokeStyle: '',
  lineWidth: 1,
  lineCap: 'butt',
  lineJoin: 'miter',
  textAlign: 'left',
  textBaseline: 'alphabetic',
  globalAlpha: 1,
  save() {},
  restore() {},
  scale() {},
  translate() {},
  rotate() {},
  clearRect() {},
  fillRect() {},
  strokeRect() {},
  beginPath() {},
  closePath() {},
  moveTo() {},
  lineTo() {},
  arc() {},
  rect() {},
  clip() {},
  fill() {},
  stroke() {},
  fillText() {},
  setLineDash() {},
  measureText: (text: string) => ({ width: text.length * 7 }),
  createLinearGradient: () => ({ addColorStop() {} }),
}
Object.defineProperty(dom.window.HTMLCanvasElement.prototype, 'getContext', {
  configurable: true,
  value: () => stubCanvasCtx,
})

Object.assign(globalThis, {
  React,
  window: dom.window,
  document: dom.window.document,
  HTMLElement: dom.window.HTMLElement,
  SVGElement: dom.window.SVGElement,
  Node: dom.window.Node,
  Event: dom.window.Event,
  CustomEvent: dom.window.CustomEvent,
  MutationObserver: dom.window.MutationObserver,
  ResizeObserver: StubResizeObserver,
  Path2D: StubPath2D,
  matchMedia: matchMediaStub,
  devicePixelRatio: 1,
  getComputedStyle: dom.window.getComputedStyle.bind(dom.window),
  IS_REACT_ACT_ENVIRONMENT: true,
})
Object.assign(dom.window, { ResizeObserver: StubResizeObserver, Path2D: StubPath2D, devicePixelRatio: 1 })

const { ShellProvider } = await import('../src/shell/ShellProvider.tsx')
const { ShellContext } = await import('../src/shell/shellContext.ts')
const { useShell } = await import('../src/shell/useShell.ts')
const { default: OverviewPage } = await import('../src/pages/OverviewPage.tsx')

const root = createRoot(document.getElementById('root')!)

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

async function flushMicrotasks(): Promise<void> {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 15))
  })
}

beforeEach(async () => {
  await act(async () => root.render(null))
  dom.window.localStorage.clear()
  dom.window.sessionStorage.clear()
})

after(async () => {
  await act(async () => root.unmount())
  dom.window.close()
})

test('ShellProvider polls /api/shell-summary with >=5s floor and blocks stale device responses on switch', async () => {
  const seenRequests: Array<{ url: string; signal?: AbortSignal | null }> = []
  const intervals: number[] = []
  let resolveSlowSummary: ((resp: Response) => void) | null = null
  let slowSignal: AbortSignal | null | undefined

  const origSetInterval = dom.window.setInterval.bind(dom.window)
  const origClearInterval = dom.window.clearInterval.bind(dom.window)
  const origFetch = globalThis.fetch

  dom.window.setInterval = ((fn: TimerHandler, delay?: number) => {
    if (typeof delay === 'number') intervals.push(delay)
    return origSetInterval(fn, delay)
  }) as typeof dom.window.setInterval

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input.toString()
    seenRequests.push({ url, signal: init?.signal })
    if (url === '/api/devices') {
      return jsonResponse({
        devices: [
          { id: 'dev-a', name: 'Monitored A', enabled: true, monitoringEnabled: true, archived: false, healthy: true, routerName: 'A', version: '7.18', updatedAt: '2026-01-01T00:00:00Z' },
          { id: 'dev-b', name: 'Managed B', enabled: true, monitoringEnabled: false, archived: false, healthy: false, routerName: '', version: '', updatedAt: '' },
          { id: 'dev-c', name: 'Monitored C', enabled: true, monitoringEnabled: true, archived: false, healthy: true, routerName: 'C', version: '7.18', updatedAt: '2026-01-01T00:00:00Z' },
        ],
      })
    }
    if (url === '/api/viewer-heartbeat') {
      return jsonResponse({ activeUntil: '2026-01-01T00:01:00Z' })
    }
    if (url === '/api/shell-summary?device=dev-a') {
      slowSignal = init?.signal
      return await new Promise<Response>((resolve) => {
        resolveSlowSummary = resolve
      })
    }
    if (url === '/api/shell-summary?device=dev-c') {
      return jsonResponse({
        alerts: [{ id: 'alert-c', level: 'warning', source: 'mem', message: 'from dev-c', timestamp: '2026-01-01T00:00:00Z' }],
        warnings: ['warning c', 'warning c'],
      })
    }
    return jsonResponse({})
  }) as typeof fetch

  let latestShell: ShellContextValue | null = null
  function Probe() {
    const shell = useShell()
    useEffect(() => {
      latestShell = shell
    })
    return null
  }

  try {
    await act(async () => {
      root.render(
        <ShellProvider>
          <Probe />
        </ShellProvider>,
      )
    })
    await flushMicrotasks()

    assert.equal(seenRequests.some((r) => r.url.includes('/api/dashboard')), false, 'ShellProvider must never poll /api/dashboard')
    assert.equal(seenRequests.some((r) => r.url === '/api/shell-summary?device=dev-a'), true, 'ShellProvider must poll /api/shell-summary')
    assert.equal(intervals.includes(5000), true, `expected 5000ms floor interval when refreshMs=1000, got ${JSON.stringify(intervals)}`)
    assert.equal(intervals.includes(1000), false, `must not schedule 1000ms summary interval, got ${JSON.stringify(intervals)}`)
    assert.ok(resolveSlowSummary, 'expected inflight dev-a summary request')

    // Switch to management-only device B while dev-a summary is still inflight.
    await act(async () => {
      latestShell!.selectDevice('dev-b')
    })
    await flushMicrotasks()

    assert.equal(slowSignal?.aborted, true, 'switching devices must abort prior /api/shell-summary request')

    // Even if dev-a's response resolves late after switch, stale alerts/warnings must NOT leak into state.
    await act(async () => {
      resolveSlowSummary!(
        jsonResponse({
          alerts: [{ id: 'stale-a', level: 'warning', source: 'cpu', message: 'from dev-a', timestamp: '2026-01-01T00:00:00Z' }],
          warnings: ['stale warning from dev-a'],
        }),
      )
    })
    await flushMicrotasks()

    assert.deepEqual(latestShell!.alerts, [], 'stale alerts from previous device must be ignored')
    assert.deepEqual(latestShell!.warnings, [], 'stale warnings from previous device must be ignored')

    // Switch to monitored device C and verify its deduplicated summary loads cleanly.
    await act(async () => {
      latestShell!.selectDevice('dev-c')
    })
    await flushMicrotasks()
    assert.equal(latestShell!.alerts.length, 1)
    assert.equal(latestShell!.alerts[0].id, 'alert-c')
    assert.deepEqual(latestShell!.warnings, ['warning c'])
  } finally {
    await act(async () => root.render(null))
    dom.window.setInterval = origSetInterval
    dom.window.clearInterval = origClearInterval
    globalThis.fetch = origFetch
  }
})

test('OverviewPage skips un-scoped fetches when deviceId is empty and reuses overview.chartSamples for 5m window', async () => {
  const seenUrls: string[] = []
  const origFetch = globalThis.fetch
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = typeof input === 'string' ? input : input.toString()
    seenUrls.push(url)
    if (url.startsWith('/api/realtime')) {
      return jsonResponse({
        routerName: 'RB5009',
        platform: 'MikroTik',
        version: '7.18',
        boardName: 'RB5009',
        uptime: '1d',
        cpuLoadPercent: 12,
        memoryUsedPercent: 30,
        memoryUsedBytes: 300,
        memoryTotalBytes: 1000,
        storageUsedPercent: 20,
        storageUsedBytes: 200,
        storageTotalBytes: 1000,
        connectedDeviceCount: 1,
        connectionCount: 10,
        terminalStateCounts: { online: 1, inactive: 0, offline: 0 },
        connectionProtocolCounts: { tcp: 8, udp: 2, other: 0 },
        uploadBps: 1000,
        downloadBps: 2000,
        trafficInterfaces: ['ether1'],
        healthEnabled: true,
        updatedAt: '2026-01-01T00:00:00Z',
        chartSamples: [
          { timestamp: '2026-01-01T00:00:00Z', uploadBps: 1000, downloadBps: 2000 },
          { timestamp: '2026-01-01T00:00:05Z', uploadBps: 1200, downloadBps: 2400 },
        ],
        systemResource: { architectureName: 'arm64', cpu: 'ARM', cpuCount: '4', cpuFrequency: '1400' },
      })
    }
    if (url.startsWith('/api/terminals')) return jsonResponse({ terminals: [] })
    if (url.startsWith('/api/interfaces')) return jsonResponse({ interfaces: [] })
    if (url.startsWith('/api/traffic-history')) {
      return jsonResponse({
        window: '1h',
        samples: [{ timestamp: '2026-01-01T00:00:00Z', uploadBps: 500, downloadBps: 900 }],
        trafficInterfaces: ['ether1'],
      })
    }
    if (url === '/api/settings') return jsonResponse({ collection: { realtimePollIntervalSeconds: 1 }, devices: [] })
    return jsonResponse({})
  }) as typeof fetch

  function makeShell(selectedDeviceId: string): ShellContextValue {
    return {
      view: 'overview',
      navigate: () => {},
      devices: selectedDeviceId
        ? [{ id: selectedDeviceId, name: 'Main ROS', enabled: true, monitoringEnabled: true, archived: false, healthy: true, routerName: 'RB5009', version: '7.18', updatedAt: '2026-01-01T00:00:00Z' }]
        : [],
      devicesLoading: false,
      selectedDeviceId,
      selectDevice: () => {},
      scopedPath: (path: string) => (selectedDeviceId ? `${path}?device=${selectedDeviceId}` : path),
      refreshMs: 0,
      setRefreshMs: () => {},
      reloadNonce: 0,
      requestReload: () => {},
      alerts: [],
      warnings: [],
      theme: 'light',
      toggleTheme: () => {},
    }
  }

  try {
    // 1. Empty deviceId must fire ZERO API requests.
    await act(async () => {
      root.render(
        <ShellContext.Provider value={makeShell('')}>
          <OverviewPage />
        </ShellContext.Provider>,
      )
    })
    await flushMicrotasks()
    assert.deepEqual(seenUrls, [], `expected zero requests when deviceId is empty, got ${JSON.stringify(seenUrls)}`)

    // 2. Active device on default 5m window must NOT fetch /api/traffic-history.
    await act(async () => {
      root.render(
        <ShellContext.Provider value={makeShell('dev-a')}>
          <OverviewPage />
        </ShellContext.Provider>,
      )
    })
    await flushMicrotasks()
    assert.equal(seenUrls.some((u) => u === '/api/realtime?device=dev-a'), true)
    assert.equal(seenUrls.some((u) => u === '/api/terminals?device=dev-a'), true)
    assert.equal(seenUrls.some((u) => u === '/api/interfaces?device=dev-a'), true)
    assert.equal(seenUrls.some((u) => u.includes('/api/traffic-history')), false, `5m window must reuse overview.chartSamples instead of calling /api/traffic-history, got ${JSON.stringify(seenUrls)}`)

    // 3. Switching to 1h window triggers /api/traffic-history?window=1h&device=dev-a.
    const tab1h = Array.from(document.querySelectorAll('button')).find((btn) => btn.textContent?.trim() === '1h')
    assert.ok(tab1h, 'expected 1h traffic window tab')
    await act(async () => {
      tab1h.click()
    })
    await flushMicrotasks()
    assert.equal(
      seenUrls.some((u) => u === '/api/traffic-history?window=1h&device=dev-a'),
      true,
      `switching to 1h must poll /api/traffic-history?window=1h&device=dev-a, got ${JSON.stringify(seenUrls)}`,
    )
  } finally {
    await act(async () => root.render(null))
    globalThis.fetch = origFetch
  }
})
