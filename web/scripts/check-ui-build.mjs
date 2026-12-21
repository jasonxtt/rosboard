import assert from 'node:assert/strict'
import { readFileSync, existsSync } from 'node:fs'
import { resolve } from 'node:path'

const dist = resolve(import.meta.dirname, '../../internal/ui/dist')
const manifest = JSON.parse(readFileSync(resolve(dist, '.vite/manifest.json'), 'utf8'))

function cssOf(key, visited = new Set()) {
  if (visited.has(key)) return new Set()
  visited.add(key)
  const item = manifest[key]
  assert.ok(item, `Missing manifest entry ${key}`)
  const css = new Set(item.css ?? [])
  for (const dependency of item.imports ?? []) for (const file of cssOf(dependency, visited)) css.add(file)
  return css
}

const entry = manifest['index.html']
assert.ok(entry, 'Missing index.html manifest entry')
const entryCSS = cssOf('index.html')
assert.ok(entryCSS.size > 0, 'Aurora UI entry must include stylesheet assets')

for (const [key, item] of Object.entries(manifest)) {
  assert.ok(!key.startsWith('src/compact/'), `Retired Compact UI entry leaked: ${key}`)
  for (const file of [item.file, ...(item.css ?? []), ...(item.assets ?? [])]) {
    assert.ok(existsSync(resolve(dist, file)), `Missing built asset ${file}`)
  }
}

const containerAurora = cssOf('src/pages/ContainersPage.tsx')
assert.ok(containerAurora.size > 0, 'Container page CSS missing from manifest')

for (const [key, item] of Object.entries(manifest)) {
  assert.ok(!/container-preview|^dev\//.test(key), `Development entry leaked: ${key}`)
  if (item.file.endsWith('.js')) {
    assert.ok(
      !/demo-router|demo-edge|shared-config.*172\.20\.0/.test(readFileSync(resolve(dist, item.file), 'utf8')),
      'Simulation fixture leaked into production',
    )
  }
}
assert.ok(!existsSync(resolve(dist, 'container-preview.html')), 'Preview HTML must not ship')
console.log(`Aurora UI build verified: ${entryCSS.size} entry CSS assets, container styles present, all manifest assets exist, and no dev/Compact artifacts leaked.`)
