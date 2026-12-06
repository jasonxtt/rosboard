import assert from 'node:assert/strict'
import { after, beforeEach, test } from 'node:test'
import { JSDOM } from 'jsdom'
import React, { act } from 'react'
import { createRoot } from 'react-dom/client'
import { renderToStaticMarkup } from 'react-dom/server'

const dom = new JSDOM('<!doctype html><html><body><div id="root"></div></body></html>', { url: 'http://localhost/' })
Object.assign(globalThis, {
  React,
  window: dom.window,
  document: dom.window.document,
  HTMLElement: dom.window.HTMLElement,
  MutationObserver: dom.window.MutationObserver,
  getComputedStyle: dom.window.getComputedStyle.bind(dom.window),
  IS_REACT_ACT_ENVIRONMENT: true,
})

const { RestartingBanner } = await import('../src/features/settings/DevicesSection.tsx')
const { CollectionForm } = await import('../src/features/settings/CollectionForm.tsx')
const root = createRoot(document.getElementById('root')!)

beforeEach(async () => {
  await act(async () => root.render(null))
})
after(async () => {
  await act(async () => root.unmount())
  dom.window.close()
})

test('RestartingBanner stays hidden during hot-reload waiting and renders only when restarting', () => {
  const noopRun = async () => undefined
  assert.equal(renderToStaticMarkup(<RestartingBanner gate={{ waiting: true, restarting: false, offline: false, run: noopRun }} />), '')
  assert.match(renderToStaticMarkup(<RestartingBanner gate={{ waiting: true, restarting: true, offline: false, run: noopRun }} />), /已保存，等待面板重启/)
  assert.match(renderToStaticMarkup(<RestartingBanner gate={{ waiting: true, restarting: true, offline: true, run: noopRun }} />), /面板已断开，正在等待恢复/)
})

test('CollectionForm notifies parent onChanged after hot-reload save without page reload', async () => {
  let changed = 0
  let fetchCalled = 0
  const originalFetch = globalThis.fetch
  globalThis.fetch = (async () => {
    fetchCalled += 1
    return new Response(JSON.stringify({ ok: true, restarting: false }), { status: 200, headers: { 'Content-Type': 'application/json' } })
  }) as typeof fetch
  try {
    await act(async () => {
      root.render(
        <CollectionForm
          settings={{ pollIntervalSeconds: 10, realtimePollIntervalSeconds: 1, terminalPollIntervalSeconds: 5, sampleRetentionHours: 48 }}
          restartGate={{
            waiting: false,
            restarting: false,
            offline: false,
            run: async (action, onSettled) => {
              const result = await action()
              if (!result?.restarting) onSettled?.()
            },
          }}
          onChanged={() => {
            changed += 1
          }}
        />,
      )
    })
    const form = document.querySelector('form')!
    await act(async () => {
      form.dispatchEvent(new dom.window.Event('submit', { bubbles: true, cancelable: true }))
    })
    assert.equal(fetchCalled, 1)
    assert.equal(changed, 1)
  } finally {
    globalThis.fetch = originalFetch
  }
})
