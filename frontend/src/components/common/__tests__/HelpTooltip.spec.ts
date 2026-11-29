import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import HelpTooltip from '@/components/common/HelpTooltip.vue'

enableAutoUnmount(afterEach)

function getTooltipElement(): HTMLDivElement {
  const tooltip = document.body.querySelector('[role="tooltip"]')
  if (!(tooltip instanceof HTMLDivElement)) {
    throw new Error('tooltip element not found')
  }
  return tooltip
}

describe('HelpTooltip', () => {
  afterEach(() => {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
    document.body.innerHTML = ''
  })

  it('keeps the existing hover interaction by default', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: {
        content: 'hover details',
      },
    })

    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()

    expect(tooltip.style.display).toBe('none')

    await trigger.trigger('mouseenter')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    await trigger.trigger('mouseleave')
    await nextTick()
    expect(tooltip.style.display).toBe('none')
  })

  it('keeps a hover tooltip open while the pointer moves between the trigger and the tooltip', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: {
        content: 'copyable details',
      },
    })

    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()

    await trigger.trigger('mouseenter')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    await trigger.trigger('mouseleave', { relatedTarget: tooltip })
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    tooltip.dispatchEvent(new MouseEvent('mouseleave', { relatedTarget: trigger.element }))
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    tooltip.dispatchEvent(new MouseEvent('mouseleave', { relatedTarget: null }))
    await nextTick()
    expect(tooltip.style.display).toBe('none')
  })

  it('bridges Tab and Shift+Tab between the trigger and tooltip links', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      slots: { trigger: '<button type="button">Help</button>', default: '<a href="#details">Details</a>' }
    })
    const trigger = wrapper.get('button').element as HTMLButtonElement
    const tooltip = getTooltipElement()
    const link = tooltip.querySelector('a')!
    trigger.focus()
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    await wrapper.get('button').trigger('keydown', { key: 'Tab' })
    await nextTick()
    expect(document.activeElement).toBe(link)
    expect(tooltip.style.display).not.toBe('none')

    link.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', shiftKey: true, bubbles: true, cancelable: true }))
    await nextTick()
    expect(document.activeElement).toBe(trigger)

    await wrapper.get('button').trigger('keydown', { key: 'Tab' })
    link.blur()
    await nextTick()
    expect(tooltip.style.display).toBe('none')
  })

  it('keeps the tooltip visible when focus leaves a hovered trigger', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      slots: { trigger: '<button type="button">Help</button>', default: 'Details' }
    })
    const trigger = wrapper.get<HTMLButtonElement>('button')
    trigger.element.focus()
    await wrapper.get('.group').trigger('mouseenter')
    trigger.element.blur()
    await nextTick()
    expect(getTooltipElement().style.display).not.toBe('none')

    await wrapper.get('.group').trigger('mouseleave')
    expect(getTooltipElement().style.display).toBe('none')
  })

  it('removes the final tooltip link from sequential focus when tabbing forward', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      slots: { trigger: '<button type="button">Final control</button>', default: '<a href="#details">Details</a>' }
    })
    const trigger = wrapper.get('button').element
    const tooltip = getTooltipElement()
    const link = tooltip.querySelector('a')!
    trigger.focus()
    await nextTick()
    await wrapper.get('button').trigger('keydown', { key: 'Tab' })
    expect(document.activeElement).toBe(link)

    const tab = new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true })
    link.dispatchEvent(tab)
    expect(document.activeElement).toBe(trigger)
    expect(tab.defaultPrevented).toBe(false)
    expect(tooltip.hasAttribute('inert')).toBe(true)
    await nextTick()
    expect(tooltip.style.display).toBe('none')
  })

  it('returns focus to the trigger when Escape closes focused tooltip content', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      slots: { trigger: '<button type="button">Help</button>', default: '<a href="#details">Details</a>' }
    })
    const trigger = wrapper.get('button').element
    const tooltip = getTooltipElement()
    const link = tooltip.querySelector('a')!
    trigger.focus()
    await nextTick()
    await wrapper.get('button').trigger('keydown', { key: 'Tab' })
    expect(document.activeElement).toBe(link)

    link.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    await nextTick()
    expect(document.activeElement).toBe(trigger)
    expect(tooltip.style.display).toBe('none')
  })

  it.each([true, false])('skips CSS-hidden tooltip links when tabbing, visible link %s', async (showLink) => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      slots: {
        trigger: '<button type="button">Help</button>',
        default: '<a href="#hidden" style="display:none">Hidden</a>' +
          '<div style="display:none"><a href="#hidden-parent">Hidden parent</a></div>' +
          (showLink ? '<a href="#shown">Shown</a>' : '')
      }
    })
    const trigger = wrapper.get('button').element
    trigger.focus()
    await nextTick()
    const event = new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true })
    trigger.dispatchEvent(event)
    const expectedFocus = showLink ? getTooltipElement().querySelector('[href="#shown"]') : trigger
    expect(document.activeElement).toBe(expectedFocus)
    expect(event.defaultPrevented).toBe(showLink)
  })

  it('does not include the hover bridge when fitting the tooltip above its trigger', async () => {
    const wrapper = mount(HelpTooltip, { props: { content: 'copyable details' } })
    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()
    vi.spyOn(trigger.element, 'getBoundingClientRect').mockReturnValue(new DOMRect(80, 100, 16, 16))
    vi.spyOn(tooltip, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 256, 40))
    vi.spyOn(tooltip, 'scrollHeight', 'get').mockReturnValue(52)
    await trigger.trigger('mouseenter')
    await nextTick()
    expect(tooltip.style.top).toBe('52px')
  })

  it('supports click-to-toggle details and closes on outside click', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: {
        content: 'click details',
        trigger: 'click',
      },
    })

    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()

    expect(tooltip.style.display).toBe('none')

    await trigger.trigger('click')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')
    expect(tooltip.textContent).toContain('click details')

    const closeButton = tooltip.querySelector('button[aria-label="Close"]')
    if (!(closeButton instanceof HTMLButtonElement)) {
      throw new Error('close button not found')
    }
    closeButton.click()
    await nextTick()
    expect(tooltip.style.display).toBe('none')

    await trigger.trigger('click')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    document.body.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await nextTick()
    expect(tooltip.style.display).toBe('none')
  })

  it('keeps the trigger usable when both sides are shorter than the tooltip', async () => {
    vi.stubGlobal('innerHeight', 250)
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: { content: 'long details', trigger: 'click' },
    })
    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()
    vi.spyOn(trigger.element, 'getBoundingClientRect').mockReturnValue(new DOMRect(80, 100, 16, 16))
    vi.spyOn(tooltip, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 256, 180))
    await trigger.trigger('click')
    await nextTick()
    expect(tooltip.style.top).toBe('124px')
    expect(tooltip.style.maxHeight).toBe('118px')
    await trigger.trigger('click')
    expect(tooltip.style.display).toBe('none')
  })

  it.each([
    { scrollX: 120, scrollY: 0 },
    { scrollX: 0, scrollY: 240 },
    { scrollX: 120, scrollY: 240 },
  ])('uses viewport coordinates when opening with scroll ($scrollX, $scrollY)', async ({ scrollX, scrollY }) => {
    vi.stubGlobal('scrollX', scrollX)
    vi.stubGlobal('scrollY', scrollY)
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: { content: 'positioned details' },
    })
    const trigger = wrapper.get('.group')
    vi.spyOn(trigger.element, 'getBoundingClientRect').mockReturnValue(new DOMRect(80, 160, 24, 24))

    await trigger.trigger('mouseenter')
    await nextTick()

    const tooltip = getTooltipElement()
    expect(tooltip.style.display).not.toBe('none')
    expect(tooltip.classList.contains('fixed')).toBe(true)
    expect(tooltip.style.left).toBe('92px')
    expect(tooltip.style.top).toBe('152px')
  })

  it('keeps the tooltip inside a narrow mobile viewport', async () => {
    vi.stubGlobal('innerWidth', 375)
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: { content: 'edge details' },
    })
    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()
    // 图标贴在视口左侧、靠近顶部：居中会向左溢出，上方也放不下
    vi.spyOn(trigger.element, 'getBoundingClientRect').mockReturnValue(new DOMRect(20, 40, 16, 16))
    vi.spyOn(tooltip, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 256, 80))

    await trigger.trigger('mouseenter')
    await nextTick()

    expect(tooltip.style.left).toBe('8px')
    expect(tooltip.style.top).toBe('64px')
  })

  it.each(['window scroll', 'nested scroll', 'resize'] as const)(
    'recalculates viewport coordinates for an open tooltip on %s',
    async (change) => {
      const container = document.createElement('div')
      document.body.appendChild(container)
      const wrapper = mount(HelpTooltip, {
        attachTo: container,
        props: { content: 'moving details', trigger: 'click' },
      })
      const trigger = wrapper.get('.group')
      const getBoundingClientRect = vi.spyOn(trigger.element, 'getBoundingClientRect')
        .mockReturnValue(new DOMRect(80, 160, 24, 24))

      await trigger.trigger('click')
      await nextTick()

      const tooltip = getTooltipElement()
      expect(tooltip.style.left).toBe('92px')
      expect(tooltip.style.top).toBe('152px')

      vi.stubGlobal('scrollX', 120)
      vi.stubGlobal('scrollY', 240)
      getBoundingClientRect.mockReturnValue(new DOMRect(40, 100, 32, 24))

      if (change === 'nested scroll') {
        container.dispatchEvent(new Event('scroll', { bubbles: false }))
      } else {
        window.dispatchEvent(new Event(change === 'resize' ? 'resize' : 'scroll'))
      }
      await nextTick()

      expect(tooltip.style.display).not.toBe('none')
      expect(getBoundingClientRect).toHaveBeenCalledTimes(2)
      expect(tooltip.style.left).toBe('56px')
      expect(tooltip.style.top).toBe('92px')
    },
  )
})
