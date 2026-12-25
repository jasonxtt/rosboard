import assert from 'node:assert/strict'
import test from 'node:test'
import { withGaps } from '../src/charts/chartRuntime'
import { describeSensor, formatQueueRate, formatUptime } from '../src/lib/format'

test('RouterOS uptime shapes read as days, hours and minutes', () => {
  assert.equal(formatUptime('3w2d4h12m33s'), '23 天 4 小时')
  assert.equal(formatUptime('1w2d04:05:06'), '9 天 4 小时')
  assert.equal(formatUptime('04:05:06'), '4 小时 5 分')
  assert.equal(formatUptime('12m33s'), '12 分 33 秒')
  assert.equal(formatUptime(''), '-')
  assert.equal(formatUptime('unknown'), 'unknown')
})

test('queue rates keep upload and download apart', () => {
  assert.equal(formatQueueRate('1200000/8400000'), '↑ 1.20 Mbps · ↓ 8.40 Mbps')
  assert.equal(formatQueueRate('8400000'), '8.40 Mbps')
  assert.equal(formatQueueRate(''), '-')
  assert.equal(formatQueueRate('10M/20M'), '10M/20M')
})

test('sensor names map to Chinese labels and keep their index', () => {
  assert.deepEqual(describeSensor({ name: 'cpu-temperature', value: '52', unit: 'C' }), { label: 'CPU 温度', value: '52°C' })
  assert.deepEqual(describeSensor({ name: 'fan1-speed', value: '3120', unit: 'RPM' }), { label: '风扇转速 1', value: '3120 转/分' })
  assert.deepEqual(describeSensor({ name: 'psu1-voltage', value: '24.1', unit: 'V' }), { label: '电压 1', value: '24.1 V' })
  assert.deepEqual(describeSensor({ name: 'mystery2', value: 'ok', unit: '' }), { label: 'mystery2', value: 'ok' })
})

test('chart lines break across an outage but not across idle polls', () => {
  assert.deepEqual(withGaps([0, 1, 2, 62, 63], [[1, 1, 1, 2, 2]]), [[0, 1, 2, 62, 63], [1, 1, 1, 2, 2]])
  assert.deepEqual(withGaps([0, 1, 2, 200], [[1, 1, 1, 2]]), [[0, 1, 2, 3, 200], [1, 1, 1, null, 2]])
  assert.deepEqual(withGaps([], [[]]), [[], []])
})
