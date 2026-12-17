import type { ReactNode } from 'react'

export type ActionIconName = 'start' | 'stop' | 'logs' | 'edit' | 'restart' | 'update' | 'delete' | 'adopt'

// Action button glyphs follow the Lucide icon set (ISC), drawn inline like the
// app's other icons so every shell inherits color from the button.
const actionIconPaths: Record<ActionIconName, ReactNode> = {
  start: <path d="M6 4.5v15a1 1 0 0 0 1.5.86l12.5-7.5a1 1 0 0 0 0-1.72L7.5 3.64A1 1 0 0 0 6 4.5Z" />,
  stop: <rect x="5" y="5" width="14" height="14" rx="2" />,
  logs: <><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z" /><path d="M14 2v4a2 2 0 0 0 2 2h4" /><path d="M16 13H8M16 17H8M10 9H8" /></>,
  edit: <><path d="M21.17 6.81a1 1 0 0 0-3.99-3.99L3.84 16.17a2 2 0 0 0-.5.83l-1.32 4.35a.5.5 0 0 0 .62.62l4.35-1.32a2 2 0 0 0 .83-.5Z" /><path d="m15 5 4 4" /></>,
  restart: <><path d="M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8" /><path d="M21 3v5h-5" /></>,
  update: <><circle cx="12" cy="12" r="10" /><path d="m16 12-4-4-4 4M12 16V8" /></>,
  delete: <><path d="M3 6h18M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><path d="M10 11v6M14 11v6" /></>,
  adopt: <><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" /><path d="m7 10 5 5 5-5M12 15V3" /></>,
}

export function ActionIcon({ name }: { name: ActionIconName }) {
  return (
    <span className="action-glyph" aria-hidden="true">
      <svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round">
        {actionIconPaths[name]}
      </svg>
    </span>
  )
}
