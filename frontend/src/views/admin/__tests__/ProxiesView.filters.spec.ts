import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import ProxiesView from '../ProxiesView.vue'

const { listProxies, getAllWithCount, checkProxyQuality, testProxy } = vi.hoisted(() => ({
  listProxies: vi.fn(),
  getAllWithCount: vi.fn(),
  checkProxyQuality: vi.fn(),
  testProxy: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: { proxies: { list: listProxies, getAllWithCount, checkProxyQuality, testProxy } }
}))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: vi.fn(), showSuccess: vi.fn() }) }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key })
}))

const mountView = () => shallowMount(ProxiesView, {
  global: {
    stubs: {
      AppLayout: { template: '<div><slot /></div>' },
      TablePageLayout: {
        template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>'
      },
      DataTable: {
        name: 'DataTable',
        props: ['data'],
        template: '<div><div data-test="rows">{{ data.map(row => row.name).join(",") }}</div><div v-for="row in data" :key="row.id"><slot name="cell-actions" :row="row" /></div></div>'
      },
      Pagination: {
        props: ['page'],
        emits: ['update:page'],
        template: '<button data-test="page" @click="$emit(\'update:page\', 2)">{{ page }}</button>'
      },
      Select: {
        props: ['modelValue', 'options', 'placeholder'],
        emits: ['update:modelValue', 'change'],
        template: `<select :data-filter="placeholder" :value="modelValue"
          @change="$emit('update:modelValue', $event.target.value); $emit('change', $event.target.value)">
          <option v-for="option in options" :key="option.value" :value="option.value">{{ option.label }}</option>
        </select>`
      }
    }
  }
})

let wrapper: ReturnType<typeof mountView>

beforeEach(() => {
  vi.clearAllMocks()
  getAllWithCount.mockResolvedValue([])
  listProxies.mockResolvedValue({ items: [], total: 100, pages: 5 })
})

afterEach(() => wrapper?.unmount())

describe('proxy list filter pagination', () => {
  it.each([
    ['protocol', 'admin.proxies.allProtocols', 'socks5', ''],
    ['protocol', 'admin.proxies.allProtocols', '', 'http'],
    ['status', 'admin.proxies.allStatus', 'expired', ''],
    ['status', 'admin.proxies.allStatus', '', 'active']
  ])('starts at page one when changing %s through %s to "%s"', async (field, placeholder, value, initial) => {
    wrapper = mountView()
    await flushPromises()
    const filter = wrapper.get(`select[data-filter="${placeholder}"]`)
    if (initial) {
      await filter.setValue(initial)
      await flushPromises()
    }
    await wrapper.get('[data-test="page"]').trigger('click')
    await flushPromises()
    expect(listProxies.mock.lastCall?.[0]).toBe(2)
    const [, pageSize, previousFilters] = listProxies.mock.lastCall!
    listProxies.mockImplementation(async (page) => ({
      items: page === 1 ? [{ id: 1, name: 'matching-proxy' }] : [],
      total: 1,
      pages: 1
    }))

    await filter.setValue(value)
    await flushPromises()

    expect(listProxies).toHaveBeenLastCalledWith(
      1, pageSize, { ...previousFilters, [field]: value || undefined },
      { signal: expect.any(AbortSignal) }
    )
    expect(wrapper.get('[data-test="page"]').text()).toBe('1')
    expect(wrapper.get('[data-test="rows"]').text()).toBe('matching-proxy')
  })

  it('keeps the current page when refreshing the same filter', async () => {
    wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-test="page"]').trigger('click')
    await flushPromises()

    await wrapper.get('button[title="common.refresh"]').trigger('click')
    await flushPromises()

    expect(listProxies.mock.lastCall?.[0]).toBe(2)
    expect(wrapper.get('[data-test="page"]').text()).toBe('2')
  })

  it.each([
    ['900', '100'],
    ['123900', '123100']
  ])('keeps newer proxy quality and latency at fractions %s and %s', async (newerFraction, olderFraction) => {
    const row = { id: 1, name: 'proxy', status: 'active' }
    const checkedAt = '2026-11-28T12:00:00'
    const report = (fraction: string, score: number, latency: number) => ({
      proxy_id: row.id, grade: 'A', score, summary: `score ${score}`, base_latency_ms: latency,
      passed_count: 1, warn_count: 0, failed_count: 0, challenge_count: 0,
      checked_at: Date.parse(`${checkedAt}Z`) / 1000,
      latency_checked_at: `${checkedAt}.${fraction}Z`,
      items: [{ target: 'base_connectivity', status: 'pass' }]
    })
    const newer = report(newerFraction, 98, 41)
    let finishOlder!: (result: ReturnType<typeof report>) => void
    checkProxyQuality.mockReturnValueOnce(new Promise(resolve => { finishOlder = resolve })).mockResolvedValueOnce(newer)
    listProxies
      .mockResolvedValueOnce({ items: [row], total: 1, pages: 1 })
      .mockResolvedValueOnce({ items: [row], total: 1, pages: 1 })
      .mockResolvedValueOnce({ items: [{
        ...row, quality_checked: newer.checked_at, quality_observed_at: newer.latency_checked_at,
        quality_score: newer.score, quality_summary: newer.summary, latency_ms: newer.base_latency_ms,
        latency_checked_at: newer.latency_checked_at
      }], total: 1, pages: 1 })
    wrapper = mountView()
    await flushPromises()
    const rowActions = wrapper.findAll('button')
    const quality = rowActions.find(button => button.text() === 'admin.proxies.qualityCheck')
    expect(quality).toBeDefined()
    await quality?.trigger('click')
    await wrapper.get('button[title="admin.proxies.batchQualityCheck"]').trigger('click')
    await flushPromises()
    expect(checkProxyQuality).toHaveBeenCalledTimes(2)
    const table = wrapper.getComponent({ name: 'DataTable' })
    expect(table.props('data')[0]?.quality_observed_at).toBe(newer.latency_checked_at)
    finishOlder(report(olderFraction, 67, 95))
    await flushPromises()

    expect(table.props('data')[0]).toMatchObject({ quality_score: 98, quality_summary: 'score 98', latency_ms: 41 })
  })

  it('applies a legacy test response without comparing browser and server clocks', async () => {
    listProxies.mockResolvedValueOnce({
      items: [{ id: 1, name: 'proxy', status: 'active', latency_ms: 41, latency_checked_at: '2099-01-01T00:00:00Z' }],
      total: 1, pages: 1
    })
    testProxy.mockResolvedValueOnce({ success: true, latency_ms: 26, ip_address: '192.0.2.1' })
    wrapper = mountView()
    await flushPromises()

    const testConnection = wrapper.getComponent({ name: 'DataTable' }).findAll('button')
      .find(button => button.text() === 'admin.proxies.testConnection')
    expect(testConnection).toBeDefined()
    await testConnection?.trigger('click')
    await flushPromises()
    const row = wrapper.getComponent({ name: 'DataTable' }).props('data')[0]
    expect(row).toMatchObject({ latency_ms: 26, ip_address: '192.0.2.1' })
    expect(row.latency_checked_at).toBeUndefined()
  })

  it.each([true, false])('applies a delayed proxy check only to the same connection revision, changed %s', async (changed) => {
    const revision = '2026-11-28T11:00:00.000001Z'
    const updated = '2026-11-28T11:00:00.000002Z'
    const row = { id: 1, name: 'proxy', host: 'old.example', status: 'active', updated_at: revision, connection_changed_at: revision }
    const updatedRow = {
      ...row, name: 'renamed proxy', updated_at: updated, connection_changed_at: changed ? updated : revision,
      host: changed ? 'new.example' : row.host
    }
    const failure = {
      proxy_id: row.id, grade: 'F', score: 0, summary: 'cannot connect', passed_count: 0, warn_count: 0, failed_count: 1,
      challenge_count: 0, checked_at: Date.parse('2026-11-28T12:00:00Z') / 1000,
      latency_checked_at: '2026-11-28T12:00:00.123456Z', items: [{ target: 'base_connectivity', status: 'failed' }]
    }
    let finish!: (result: typeof failure) => void
    checkProxyQuality.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    listProxies
      .mockResolvedValueOnce({ items: [row], total: 1, pages: 1 })
      .mockResolvedValueOnce({ items: [updatedRow], total: 1, pages: 1 })
    wrapper = mountView()
    await flushPromises()
    const table = wrapper.getComponent({ name: 'DataTable' })
    const quality = table.findAll('button').find(button => button.text() === 'admin.proxies.qualityCheck')
    expect(quality).toBeDefined()
    await quality?.trigger('click')
    await wrapper.get('button[title="common.refresh"]').trigger('click')
    await flushPromises()
    expect(table.props('data')[0]?.updated_at).toBe(updated)
    finish(failure)
    await flushPromises()

    expect(table.props('data')[0]?.latency_status).toBe(changed ? undefined : 'failed')
    expect(table.props('data')[0]?.quality_status).toBe(changed ? undefined : 'failed')
  })

  it('resets to page one and passes trimmed search query when searching by IP', async () => {
    vi.useFakeTimers()
    try {
      wrapper = mountView()
      await flushPromises()
      await wrapper.get('[data-test="page"]').trigger('click')
      await flushPromises()
      expect(listProxies.mock.lastCall?.[0]).toBe(2)

      listProxies.mockResolvedValueOnce({
        items: [{ id: 10, name: 'ip-matched-proxy' }],
        total: 1,
        pages: 1
      })

      const searchInput = wrapper.get('input[placeholder="admin.proxies.searchProxies"]')
      await searchInput.setValue('  192.168.1.10  ')
      await vi.advanceTimersByTimeAsync(300)
      await flushPromises()

      expect(listProxies).toHaveBeenLastCalledWith(
        1,
        expect.any(Number),
        expect.objectContaining({ search: '192.168.1.10' }),
        { signal: expect.any(AbortSignal) }
      )
      expect(wrapper.get('[data-test="page"]').text()).toBe('1')
      expect(wrapper.get('[data-test="rows"]').text()).toBe('ip-matched-proxy')

      await searchInput.setValue('   ')
      await vi.advanceTimersByTimeAsync(300)
      await flushPromises()

      expect(listProxies).toHaveBeenLastCalledWith(
        1,
        expect.any(Number),
        expect.objectContaining({ search: undefined }),
        { signal: expect.any(AbortSignal) }
      )
    } finally {
      vi.useRealTimers()
    }
  })
})
