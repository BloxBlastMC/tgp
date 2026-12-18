import { describe, expect, it, vi } from 'vitest'
import { chunkReloadCooldownMs, isChunkLoadError, reloadForNewBuild } from './chunks'

function memoryStorage() {
  const m = new Map<string, string>()
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v) }
}

describe('isChunkLoadError', () => {
  it('recognises failed dynamic imports in each browser', () => {
    expect(isChunkLoadError(new TypeError('Failed to fetch dynamically imported module: https://x/assets/RunPage-abc.js'))).toBe(true)
    expect(isChunkLoadError(new TypeError('error loading dynamically imported module: https://x/assets/a.js'))).toBe(true)
    expect(isChunkLoadError(new TypeError('Importing a module script failed.'))).toBe(true)
    expect(isChunkLoadError(new Error('Unable to preload CSS for /assets/a.css'))).toBe(true)
    const named = new Error('Loading chunk 3 failed')
    named.name = 'ChunkLoadError'
    expect(isChunkLoadError(named)).toBe(true)
  })
  it('ignores other errors', () => {
    expect(isChunkLoadError(new Error('Internal server error'))).toBe(false)
    expect(isChunkLoadError(new TypeError("Cannot read properties of undefined (reading 'name')"))).toBe(false)
    expect(isChunkLoadError('Failed to fetch dynamically imported module')).toBe(false)
    expect(isChunkLoadError(undefined)).toBe(false)
  })
})

describe('reloadForNewBuild', () => {
  it('reloads, then not again within the cooldown', () => {
    const storage = memoryStorage()
    const reload = vi.fn()
    expect(reloadForNewBuild(storage, reload, 1_000_000)).toBe(true)
    expect(reloadForNewBuild(storage, reload, 1_000_000 + chunkReloadCooldownMs - 1)).toBe(false)
    expect(reload).toHaveBeenCalledTimes(1)
  })
  it('reloads again once the cooldown has passed', () => {
    const storage = memoryStorage()
    const reload = vi.fn()
    reloadForNewBuild(storage, reload, 1_000_000)
    expect(reloadForNewBuild(storage, reload, 1_000_000 + chunkReloadCooldownMs)).toBe(true)
    expect(reload).toHaveBeenCalledTimes(2)
  })
  it('still reloads when storage is unavailable', () => {
    const reload = vi.fn()
    const broken = {
      getItem: () => {
        throw new Error('denied')
      },
      setItem: () => {},
    }
    expect(reloadForNewBuild(broken, reload, 1)).toBe(true)
    expect(reloadForNewBuild(undefined, reload, 1)).toBe(true)
    expect(reload).toHaveBeenCalledTimes(2)
  })
})
