import assert from 'node:assert/strict'
import test from 'node:test'
import { outdatedPresetTargets, planPresetSourceSwitch, ruleSourceName, type ApplicationPreset, type TargetList } from '../src/features/policy/canonical.ts'

const META = 'https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/classical/'
const BM7 = 'https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/'

const presets: ApplicationPreset[] = [
  { id: 'claude', name: 'Claude', aliases: [], ruleURL: `${META}anthropic.yaml` },
  { id: 'google', name: 'Google', aliases: [], ruleURL: `${META}google.yaml`, ipURL: `${META.replace('geosite', 'geoip')}google.yaml` },
]

function target(presetId: string, kind: 'domain' | 'ip', url: string, overrides: Partial<TargetList> = {}): TargetList {
  return {
    id: `preset:${presetId}:${kind}`, name: `${presetId} ${kind}`, kind, sourceType: 'preset', presetId, url, schedule: '7d', enabled: true,
    activeVersionId: 'v1', revision: 1, pendingDeletion: false, counts: { valid: 1 }, usage: { routingRuleCount: 1, accessRuleCount: 0 }, versions: [], ...overrides,
  }
}

test('only in-use preset lists on a replaced source need switching', () => {
  const claude = target('claude', 'domain', `${BM7}Claude/Claude.yaml`)
  const google = target('google', 'domain', `${BM7}Google/Google.yaml`)
  const googleIP = target('google', 'ip', `${BM7}Google/Google.yaml`)
  const targets = [
    claude,
    google,
    googleIP,
    target('claude', 'ip', `${BM7}Claude/Claude.yaml`),
    target('claude', 'domain', `${META}anthropic.yaml`),
    target('claude', 'domain', `${BM7}Claude/Claude.yaml`, { usage: { routingRuleCount: 0, accessRuleCount: 0 } }),
    target('claude', 'domain', `${BM7}Claude/Claude.yaml`, { pendingDeletion: true }),
    target('removed', 'domain', `${BM7}Removed/Removed.yaml`),
    target('claude', 'domain', 'https://example.test/list.yaml', { sourceType: 'url', presetId: undefined }),
  ]
  assert.deepEqual(outdatedPresetTargets(targets, presets), [claude, google, googleIP])
  assert.equal(ruleSourceName(claude.url), 'blackmatrix7')
  assert.equal(ruleSourceName(`${META}anthropic.yaml`), 'MetaCubeX')
  assert.equal(ruleSourceName('https://example.test/list.yaml'), '')
})

test('source switch plans the readable presets and reports the rest', async () => {
  const previousFetch = globalThis.fetch
  let planBody: unknown
  globalThis.fetch = async (input, init) => {
    const url = String(input)
    const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } })
    if (url.startsWith('/api/application-presets/claude/preview')) return json({ previewId: 'p1', id: 'claude', name: 'Claude', domain: { validRules: 21 }, ip: { validRules: 0 } })
    if (url.startsWith('/api/application-presets/google/preview')) return json({ code: 'fetch_failed', error: '暂时不可用' }, 502)
    if (url.startsWith('/api/policy-routing/plans')) {
      planBody = JSON.parse(String(init?.body))
      return json({ planId: 'plan', planHash: 'hash', plan: { planID: 'plan', kind: 'structural' } }, 201)
    }
    throw new Error(`unexpected request ${url}`)
  }
  try {
    const result = await planPresetSourceSwitch('edge', [
      target('claude', 'domain', `${BM7}Claude/Claude.yaml`),
      target('google', 'domain', `${BM7}Google/Google.yaml`),
    ])
    assert.equal(result.envelope?.planId, 'plan')
    assert.deepEqual(result.failed, ['google domain'])
    assert.deepEqual(planBody, { kind: 'structural', proposal: { presetSelections: [{ presetId: 'claude', previewId: 'p1', requestedKinds: ['domain'] }] } })
  } finally {
    globalThis.fetch = previousFetch
  }
})
