import { safeGet, safeSet, safeGetJSON, safeSetJSON, positionKey, startedKey, getClientToken } from './storage'

beforeEach(() => localStorage.clear())

it('round-trips values and JSON', () => {
  safeSet('k', 'v')
  expect(safeGet('k')).toBe('v')
  safeSetJSON('j', { a: 1 })
  expect(safeGetJSON('j', null)).toEqual({ a: 1 })
})

it('falls back on missing or corrupt JSON', () => {
  expect(safeGetJSON('missing', 'fb')).toBe('fb')
  safeSet('bad', '{nope')
  expect(safeGetJSON('bad', 'fb')).toBe('fb')
})

it('does not throw when storage is unavailable', () => {
  const spy = jest.spyOn(Storage.prototype, 'getItem').mockImplementation(() => { throw new Error('blocked') })
  expect(safeGet('k')).toBeNull()
  spy.mockRestore()
})

it('creates a stable client token', () => {
  const t = getClientToken()
  expect(t).toBeTruthy()
  expect(getClientToken()).toBe(t)
})

it('builds storage keys', () => {
  expect(positionKey('p', 'e')).toBe('p-e')
  expect(startedKey('p')).toBe('played-episodes-p')
})
