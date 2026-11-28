import { flushPromises, shallowMount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import PricingEntryCard from '../PricingEntryCard.vue'
import type { PricingFormEntry } from '../types'
import channelsAPI from '@/api/admin/channels'

vi.mock('@/api/admin/channels', () => ({
  default: { getModelDefaultPricing: vi.fn() },
}))

vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key }),
}))

const getModelDefaultPricing = vi.mocked(channelsAPI.getModelDefaultPricing)

function createEntry(models: string[] = []): PricingFormEntry {
  return {
    models,
    billing_mode: 'token',
    input_price: null,
    output_price: null,
    cache_write_price: null,
    cache_read_price: null,
    fast_multiplier: null,
    flex_multiplier: null,
    ultrafast_multiplier: null,
    reasoning_effort_multipliers: null,
    image_input_price: null,
    image_output_price: null,
    per_request_price: null,
    intervals: [],
    time_pricing: {
      timezone: 'Asia/Shanghai',
      weekdays_only: false,
      periods: [],
    },
  }
}

function addModels(entry: PricingFormEntry, models: string[]) {
  const wrapper = shallowMount(PricingEntryCard, { props: { entry } })
  wrapper.findComponent({ name: 'ModelTagInput' }).vm.$emit('update:models', models)
  return wrapper
}

const emittedEntries = (wrapper: ReturnType<typeof shallowMount>) =>
  (wrapper.emitted('update') ?? []).map(e => e[0] as PricingFormEntry)

describe('PricingEntryCard default price auto-fill', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    getModelDefaultPricing.mockResolvedValue({ found: true, input_price: 3e-6, output_price: 15e-6 })
  })

  it('auto-fills the default price when a model is added to an empty entry', async () => {
    const wrapper = addModels(createEntry(), ['claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).toHaveBeenCalledTimes(1)
    expect(getModelDefaultPricing).toHaveBeenCalledWith('claude-opus-4-8')
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({
      models: ['claude-opus-4-8'],
      input_price: 3,
      output_price: 15,
    })
  })

  it('keeps the cache write price entered while default pricing is loading', async () => {
    let finish!: (result: Awaited<ReturnType<typeof channelsAPI.getModelDefaultPricing>>) => void
    getModelDefaultPricing.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const models = ['gpt-6.2-sol']
    const wrapper = addModels(createEntry(), models)
    await wrapper.setProps({ entry: { ...createEntry(models), cache_write_12h_price: 4 } })
    finish({ found: true, input_price: 3e-6, cache_write_12h_price: 6e-6 })
    await flushPromises()
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({ input_price: 3, cache_write_12h_price: 4 })
  })

  it('lets administrators clear a saved OpenAI default one-hour cache write price', async () => {
    const wrapper = shallowMount(PricingEntryCard, {
      props: {
        entry: { ...createEntry(['gpt-6.2-sol']), cache_write_1h_price: 4, cache_write_12h_price: 6 },
        platform: 'openai'
      }
    })
    const label = wrapper.findAll('label').find(label => label.text() === 'admin.channels.form.cacheWrite1hPrice')
    const input = wrapper.findAll('input').find(input => input.element.parentElement === label?.element.parentElement)
    expect(input?.element.value).toBe('4')
    await input?.setValue('')
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({ cache_write_1h_price: null, cache_write_12h_price: 6 })
  })

  it('preserves a price explicitly cleared while other defaults are loading', async () => {
    let finish!: (result: Awaited<ReturnType<typeof channelsAPI.getModelDefaultPricing>>) => void
    getModelDefaultPricing.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const wrapper = shallowMount(PricingEntryCard, {
      props: { entry: createEntry(), platform: 'openai' }
    })
    wrapper.findComponent({ name: 'ModelTagInput' }).vm.$emit('update:models', ['gpt-6.2-sol'])
    await wrapper.setProps({ entry: emittedEntries(wrapper).at(-1)! })
    const label = wrapper.findAll('label').find(label => label.text() === 'admin.channels.form.cacheWrite12hPrice')
    const input = wrapper.findAll('input').find(input => input.element.parentElement === label?.element.parentElement)!
    await input.setValue('4')
    await wrapper.setProps({ entry: emittedEntries(wrapper).at(-1)! })
    await input.setValue('')
    await wrapper.setProps({ entry: emittedEntries(wrapper).at(-1)! })
    finish({ found: true, input_price: 3e-6, cache_write_12h_price: 6e-6 })
    await flushPromises()
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({ input_price: 3, cache_write_12h_price: null })
    expect(wrapper.text()).toContain('admin.channels.form.cacheWritePrice')
    expect(wrapper.text()).not.toContain('admin.channels.form.cacheWrite30mPrice')
  })

  it('does not overwrite prices when appending a model to an entry that already has one', async () => {
    const entry = createEntry(['claude-opus-4-7'])
    const wrapper = addModels(entry, ['claude-opus-4-7', 'claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({
      models: ['claude-opus-4-7', 'claude-opus-4-8'],
    })
    for (const emitted of emittedEntries(wrapper)) {
      expect(emitted.input_price).toBeNull()
      expect(emitted.output_price).toBeNull()
      expect(emitted.cache_write_price).toBeNull()
      expect(emitted.cache_read_price).toBeNull()
    }
  })

  it('does not auto-fill a shared price when several models are added to an empty entry at once', async () => {
    const wrapper = addModels(createEntry(), ['claude-opus-4-7', 'claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({
      models: ['claude-opus-4-7', 'claude-opus-4-8'],
      input_price: null,
      output_price: null,
    })
  })

  it('keeps manual prices untouched when a model is appended', async () => {
    const entry = { ...createEntry(['claude-opus-4-7']), input_price: '1.5' }
    const wrapper = addModels(entry, ['claude-opus-4-7', 'claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    for (const emitted of emittedEntries(wrapper)) {
      expect(emitted.input_price).toBe('1.5')
    }
  })
})
