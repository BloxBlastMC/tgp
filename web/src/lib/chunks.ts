/**
 * Stale-deploy handling. Code is split into content-hashed chunks; after a
 * redeploy the old chunks are gone, so a tab opened before it fails to load
 * the next page's code. The fix is a full reload to pick up the new build.
 */

/** Browser messages for a failed dynamic import, plus Vite's CSS preload error. */
const chunkErrorPrefixes = [
  'Failed to fetch dynamically imported module', // Chrome
  'error loading dynamically imported module', // Firefox
  'Importing a module script failed', // Safari
  'Unable to preload CSS', // Vite
]

/** Whether `e` means a code chunk couldn't be loaded, typically after a redeploy. */
export function isChunkLoadError(e: unknown): boolean {
  if (!(e instanceof Error)) return false
  return e.name === 'ChunkLoadError' || chunkErrorPrefixes.some((p) => e.message.startsWith(p))
}

const reloadKey = 'tgp-chunk-reload'
/** Don't reload again this soon after the last automatic reload, to avoid a loop when the server really is broken. */
export const chunkReloadCooldownMs = 10_000

type Storage = Pick<globalThis.Storage, 'getItem' | 'setItem'>

/**
 * Reloads the page to pick up a new build, unless it already did so in the
 * last few seconds. Returns whether it is reloading.
 */
export function reloadForNewBuild(storage: Storage | undefined = safeSessionStorage(), reload = () => window.location.reload(), now = Date.now()): boolean {
  try {
    const last = Number(storage?.getItem(reloadKey))
    if (last && now - last >= 0 && now - last < chunkReloadCooldownMs) return false
    storage?.setItem(reloadKey, String(now))
  } catch {
    // Storage unavailable (private mode, quota): reload anyway; worst case
    // the user sees the error page after a second failure.
  }
  reload()
  return true
}

function safeSessionStorage(): Storage | undefined {
  try {
    return window.sessionStorage
  } catch {
    return undefined
  }
}
