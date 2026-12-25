import assert from 'node:assert/strict'
import { test } from 'node:test'
import { JSDOM } from 'jsdom'
import React, { act } from 'react'
import { createRoot } from 'react-dom/client'
import { isPageLoadError } from '../src/lib/pageLoadError.ts'

const dom = new JSDOM('<!doctype html><html><body><div id="root"></div></body></html>', { url: 'http://localhost/' })
Object.assign(globalThis, { window: dom.window, document: dom.window.document, sessionStorage: dom.window.sessionStorage, IS_REACT_ACT_ENVIRONMENT: true })

const { PageBoundary } = await import('../src/shell/PageBoundary.tsx')

test('a crashing page shows a message and leaves the rest of the panel alone', async () => {
  const quiet = console.error
  console.error = () => undefined
  const root = createRoot(document.getElementById('root')!)
  const Broken = (): React.ReactNode => {
    throw new Error('boom')
  }
  await act(async () => root.render(<><nav>导航</nav><PageBoundary key="a"><Broken /></PageBoundary></>))
  assert.match(document.body.textContent ?? '', /导航.*这个页面出错了.*重新加载/)
  assert.equal(sessionStorage.length, 0, 'an ordinary error must not reload the panel')

  await act(async () => root.render(<><nav>导航</nav><PageBoundary key="b"><p>另一页</p></PageBoundary></>))
  assert.match(document.body.textContent ?? '', /另一页/)
  await act(async () => root.unmount())
  console.error = quiet
})

test('lazy page load failures are recognised in every browser wording', () => {
  for (const message of ['Failed to fetch dynamically imported module: http://x/a.js', 'error loading dynamically imported module: http://x/a.js', 'Importing a module script failed.', 'Unable to preload CSS for /assets/a.css']) {
    assert.equal(isPageLoadError(new TypeError(message)), true, message)
  }
  assert.equal(isPageLoadError(new Error('Cannot read properties of undefined')), false)
})
