import { expect, it } from 'vitest'
import { databaseOptions, listRefetchInterval } from './database-picker'

const list = { databases: ['app', 'postgres', 'ttt_backup'], default: 'app', supported: true, more: false }

it('puts the default database first and sends no name for it', () => {
  expect(databaseOptions(list, '', false)).toEqual([
    { value: '', label: 'app' }, { value: 'postgres', label: 'postgres' }, { value: 'ttt_backup', label: 'ttt_backup' },
  ])
})

it('keeps a selected database that is not in the list', () => {
  expect(databaseOptions(list, 'gone', false).at(-1)).toEqual({ value: 'gone', label: 'gone' })
  expect(databaseOptions(list, 'app', false)).toHaveLength(3)
})

it('offers the default even when the engine does not list it', () => {
  expect(databaseOptions({ ...list, databases: [] }, '', false)).toEqual([{ value: '', label: 'app' }])
})

it('labels Redis indexes', () => {
  expect(databaseOptions({ ...list, databases: ['0', '3'], default: '0' }, '3', true)).toEqual([{ value: '', label: 'db0' }, { value: '3', label: 'db3' }])
})

it('asks again after a failure or for an agent that may be updated, and not otherwise', () => {
  expect(listRefetchInterval({ status: 'error' })).toBe(15_000)
  expect(listRefetchInterval({ status: 'success', data: { ...list, supported: false } })).toBe(15_000)
  expect(listRefetchInterval({ status: 'success', data: list })).toBe(false)
  expect(listRefetchInterval({ status: 'pending' })).toBe(false)
})
