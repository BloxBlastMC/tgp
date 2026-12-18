import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it } from 'vitest'
import { clearAccountData, isAccountQuery } from './session'

describe('account data', () => {
  it('treats everything but meta and session as account data', () => {
    expect(isAccountQuery(['meta'])).toBe(false)
    expect(isAccountQuery(['session'])).toBe(false)
    expect(isAccountQuery(['repos'])).toBe(true)
    expect(isAccountQuery(['repo', 'game', 'issues'])).toBe(true)
  })

  it('clears the previous account but keeps meta and session', () => {
    const qc = new QueryClient()
    qc.setQueryData(['meta'], { org_name: 'tgp' })
    qc.setQueryData(['session'], { user: { username: 'alice' } })
    qc.setQueryData(['repos'], [{ name: 'secret' }])
    qc.setQueryData(['repo', 'secret'], { name: 'secret' })
    clearAccountData(qc)
    expect(qc.getQueryData(['meta'])).toEqual({ org_name: 'tgp' })
    expect(qc.getQueryData(['session'])).toEqual({ user: { username: 'alice' } })
    expect(qc.getQueryData(['repos'])).toBeUndefined()
    expect(qc.getQueryData(['repo', 'secret'])).toBeUndefined()
  })
})
