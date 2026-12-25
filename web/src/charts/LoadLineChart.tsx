import { useEffect, useMemo, useRef, useState } from 'react'
import uPlot from 'uplot'
import 'uplot/dist/uPlot.min.css'
import { formatDateTime } from '../lib/format'
import type { LoadSample } from '../lib/types'
import { chartFont, formatHHMM, measureAxisSize, usePalette, withGaps, type ChartPalette } from './chartRuntime'

export type LoadMetric =
  | 'cpuLoadPercent'
  | 'memoryUsedPercent'
  | 'storageUsedPercent'
  | 'onlineTerminalCount'
  | 'connectionCount'
  | 'uploadBps'
  | 'downloadBps'

type LoadLineChartProps = {
  samples: LoadSample[]
  metric: LoadMetric
  /** device resources use accent, network activity accent-2; status colors stay reserved for status */
  tone?: 'accent' | 'accent2'
  height?: number
  formatValue?: (value: number) => string
  ariaLabel?: string
}

const MINUTE = 60
const DAY = 86_400
/** Samples are minute buckets, so ticks closer than a minute only repeat labels. */
const TICK_STEPS = [1, 2, 5, 10, 15, 30, 60, 120, 180, 360, 720].map((minutes) => minutes * MINUTE).concat([1, 2, 7].map((days) => days * DAY))

/** 「14:30」 within a day; ticks a day apart (or on midnight) show the date. */
function formatTick(unixSeconds: number, step: number): string {
  const date = new Date(unixSeconds * 1000)
  const midnight = date.getHours() === 0 && date.getMinutes() === 0
  return step >= DAY || midnight ? `${date.getMonth() + 1}/${date.getDate()}` : formatHHMM(unixSeconds)
}

function buildOptions(
  palette: ChartPalette,
  height: number,
  tone: NonNullable<LoadLineChartProps['tone']>,
  formatValue: (value: number) => string,
  onCursor: (index: number | null) => void,
): uPlot.Options {
  return {
    width: 320,
    height,
    padding: [6, 18, 0, 0],
    legend: { show: false },
    cursor: { show: true, y: false, drag: { x: false, y: false } },
    scales: {
      x: { time: true },
      y: { range: (_self, min, max) => [Math.min(0, min ?? 0), (max || 1) * 1.1] },
    },
    axes: [
      {
        stroke: palette.ink3,
        font: chartFont,
        size: 26,
        gap: 6,
        incrs: TICK_STEPS,
        grid: { show: false },
        ticks: { show: false },
        values: (_self, splits, _axis, _space, step) => splits.map((ts) => formatTick(ts, step)),
      },
      {
        stroke: palette.ink3,
        font: chartFont,
        size: measureAxisSize,
        space: 36,
        grid: { show: true, stroke: palette.grid, width: 1, dash: [4, 4] },
        ticks: { show: false },
        values: (_self, splits) => splits.map((value) => formatValue(value)),
      },
    ],
    series: [
      {},
      {
        stroke: palette[tone],
        width: 1.8,
        points: { show: false },
      },
    ],
    hooks: {
      setCursor: [(self) => onCursor(self.cursor.idx ?? null)],
    },
  }
}

/** Single-series small line chart for the load-history small multiples (§8). */
export function LoadLineChart({ samples, metric, tone = 'accent', height = 120, formatValue = (value) => String(Math.round(value)), ariaLabel }: LoadLineChartProps) {
  const palette = usePalette()
  const containerRef = useRef<HTMLDivElement>(null)
  const chartRef = useRef<uPlot | null>(null)

  const data = useMemo(() => {
    const sorted = samples
      .map((sample) => ({ ts: Date.parse(sample.timestamp) / 1000, value: sample[metric] }))
      .filter((sample) => Number.isFinite(sample.ts) && Number.isFinite(sample.value) && sample.value >= 0)
      .sort((a, b) => a.ts - b.ts)
    return withGaps(sorted.map((s) => s.ts), [sorted.map((s) => s.value)]) as [number[], Array<number | null>]
  }, [samples, metric])
  const dataRef = useRef(data)
  dataRef.current = data
  const formatRef = useRef(formatValue)
  formatRef.current = formatValue
  const [cursor, setCursor] = useState<number | null>(null)

  useEffect(() => {
    const container = containerRef.current
    if (!container) return
    const chart = new uPlot(
      buildOptions(palette, height, tone, (value) => formatRef.current(value), setCursor),
      dataRef.current as uPlot.AlignedData,
      container,
    )
    chartRef.current = chart
    const observer = new ResizeObserver(() => {
      chart.setSize({ width: container.clientWidth, height })
    })
    observer.observe(container)
    return () => {
      observer.disconnect()
      chart.destroy()
      chartRef.current = null
    }
  }, [palette, height, tone])

  useEffect(() => {
    chartRef.current?.setData(data as uPlot.AlignedData)
  }, [data])

  const pointed = cursor === null ? null : data[1][cursor]
  return (
    <div className="load-line-chart" role={ariaLabel ? 'img' : undefined} aria-label={ariaLabel} aria-hidden={ariaLabel ? undefined : true}>
      <div className="chart-frame" style={{ height }}>
        <div ref={containerRef} style={{ height }} />
        {cursor !== null && pointed != null ? (
          <span className="chart-readout num">
            {formatDateTime(new Date(data[0][cursor] * 1000).toISOString())} <b>{formatValue(pointed)}</b>
          </span>
        ) : null}
        {data[0].length === 0 ? <div className="chart-empty faint">暂无历史数据</div> : null}
      </div>
    </div>
  )
}
