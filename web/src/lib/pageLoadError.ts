/** Browsers word a failed lazy page load differently; all mean the file is gone or unreachable. */
export function isPageLoadError(error: unknown): boolean {
  return /dynamically imported module|importing a module script failed|unable to preload css/i.test(error instanceof Error ? error.message : '')
}
