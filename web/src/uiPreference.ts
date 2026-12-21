/** Shared, non-sensitive browser preferences. No UI, CSS or server dependencies. */
export const PANEL_PREFERENCES_KEY = 'rosboard:panel-preferences'
export const THEME_KEY = 'rosboard:theme'
export const REFRESH_KEY = 'rosboard:refresh-ms'

export function readLocal(key: string): string | null {
  try { return window.localStorage.getItem(key) } catch { return null }
}
export function writeLocal(key: string, value: string): void {
  try { window.localStorage.setItem(key, value) } catch { /* storage may be denied */ }
}
export function removeLocal(key: string): void {
  try { window.localStorage.removeItem(key) } catch { /* session-only */ }
}
export function readSession(key: string): string | null {
  try { return window.sessionStorage.getItem(key) } catch { return null }
}
export function writeSession(key: string, value: string): void {
  try { window.sessionStorage.setItem(key, value) } catch { /* session storage may be denied */ }
}
export function removeSession(key: string): void {
  try { window.sessionStorage.removeItem(key) } catch { /* session-only */ }
}
export function readPanelRecord(): Record<string, unknown> {
  try {
    const value: unknown = JSON.parse(readLocal(PANEL_PREFERENCES_KEY) ?? '{}')
    return value && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : {}
  } catch { return {} }
}
export function savePanelRecord(values: Record<string, unknown>): void {
  writeLocal(PANEL_PREFERENCES_KEY, JSON.stringify({ ...readPanelRecord(), ...values }))
}
export function readRefreshPreference(): number {
  const stored = readLocal(REFRESH_KEY)
  const value = stored === null ? readPanelRecord().refreshMs : stored
  const ms = typeof value === 'number' || (typeof value === 'string' && value.trim() !== '') ? Number(value) : NaN
  return [0, 1000, 3000, 5000, 10000].includes(ms) ? ms : 1000
}
export function readThemePreference(): 'light' | 'dark' | null {
  const value = readLocal(THEME_KEY) ?? readPanelRecord().theme
  return value === 'light' || value === 'dark' ? value : null
}
export function resetSharedPanelPreferences(): void {
  removeLocal(PANEL_PREFERENCES_KEY)
  removeLocal(REFRESH_KEY)
  removeLocal(THEME_KEY)
}
