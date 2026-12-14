import assert from 'node:assert/strict'
import test from 'node:test'
import { NAV_GROUPS, canonicalView, viewFromHash } from '../src/shell/views.ts'
import { unifiedSourceIsValid } from '../src/features/policy/source.ts'
import { trafficRuleStatus } from '../src/features/policy/ui/ruleStatus.ts'
import type { Egress, RoutingRule } from '../src/features/policy/canonical.ts'

test('legacy policy-routing and access-control hashes redirect to unified traffic-rules', () => {
  assert.equal(viewFromHash('#/traffic-rules'), 'traffic-rules')
  assert.equal(viewFromHash('#/policy-routing'), 'traffic-rules')
  assert.equal(viewFromHash('#/access-control'), 'traffic-rules')
  assert.equal(canonicalView('policy-routing'), 'traffic-rules')
  assert.equal(canonicalView('access-control'), 'traffic-rules')

  const hostGroup = NAV_GROUPS.find((g) => g.key === 'host')
  assert.ok(hostGroup)
  assert.ok(hostGroup.items.includes('traffic-rules'))
  assert.ok(!hostGroup.items.includes('policy-routing'))
  assert.ok(!hostGroup.items.includes('access-control'))
})

test('unifiedSourceIsValid allows all-local source with optional valid exclusions', () => {
  const emptySubject = { mode: 'all', members: [], prefixes: [] } as const
  assert.equal(unifiedSourceIsValid('all', { interfaces: [], interfaceLists: [], excludePrefixes: [] }, emptySubject), true)
  assert.equal(unifiedSourceIsValid('all', { interfaces: [], interfaceLists: [], excludePrefixes: ['10.0.0.50', '10.0.0.100-10.0.0.120'] }, emptySubject), true)
  assert.equal(unifiedSourceIsValid('all', { interfaces: [], interfaceLists: [], excludePrefixes: ['invalid-ip'] }, emptySubject), false)
})

test('trafficRuleStatus handles egress, direct, block, degraded, and disabled states', () => {
  const baseRule: RoutingRule = {
    id: 'r1',
    name: 'Rule 1',
    action: 'block',
    targetScope: 'internet',
    subject: { mode: 'all', members: [], prefixes: [] },
    ingress: { interfaceLists: [], interfaces: [] },
    targetListIds: [],
    egressId: '',
    priority: 10,
    enabled: true,
    includeKeywordDomains: false,
    revision: 1,
    status: 'applied',
    issues: [],
  }
  const appliedEgress: Egress = {
    id: 'eg1',
    name: 'WAN1',
    priority: 100,
    listMode: 'shared',
    listName: '',
    dnsUpstream: '',
    fakeAlias: '',
    failureMode: 'strict',
    routerOutput: false,
    enabled: true,
    pendingDeletion: false,
    revision: 1,
    applied: true,
    families: [],
  }

  // Block & direct rules do NOT require an egress.
  assert.deepEqual(trafficRuleStatus(baseRule, undefined, false), { tone: 'ok', label: '已应用' })
  assert.deepEqual(trafficRuleStatus({ ...baseRule, action: 'direct' }, undefined, false), { tone: 'ok', label: '已应用' })
  assert.deepEqual(trafficRuleStatus({ ...baseRule, action: 'direct' }, undefined, true), { tone: 'warn', label: '待应用' })
  assert.deepEqual(trafficRuleStatus({ ...baseRule, status: 'degraded', issues: ['终端离线'] }, undefined, false), { tone: 'warn', label: '已降级' })
  assert.deepEqual(trafficRuleStatus({ ...baseRule, enabled: false }, undefined, false), { tone: 'neutral', label: '已停用' })

  // Egress rules require a healthy egress.
  assert.deepEqual(trafficRuleStatus({ ...baseRule, action: 'egress', egressId: 'eg1' }, undefined, false), { tone: 'err', label: '出口缺失' })
  assert.deepEqual(trafficRuleStatus({ ...baseRule, action: 'egress', egressId: 'eg1' }, appliedEgress, false), { tone: 'ok', label: '已应用' })
  assert.deepEqual(trafficRuleStatus({ ...baseRule, action: 'egress', egressId: 'eg1' }, { ...appliedEgress, enabled: false }, false), { tone: 'warn', label: '出口已停用' })
})
