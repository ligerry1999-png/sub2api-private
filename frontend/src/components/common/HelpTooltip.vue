<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, useTemplateRef, nextTick } from 'vue'
import type { CSSProperties } from 'vue'
import { getTooltipPosition } from '@/utils/floatingPanel'

const props = withDefaults(defineProps<{
  content?: string
  trigger?: 'hover' | 'click'
  widthClass?: string
}>(), {
  trigger: 'hover',
  widthClass: 'w-64',
})

const show = ref(false)
let triggerHovered = false
let tooltipHovered = false
let tabOrigin: HTMLElement | null = null
const triggerRef = useTemplateRef<HTMLElement>('trigger')
const tooltipRef = useTemplateRef<HTMLElement>('tooltip')
const tooltipStyle = ref<CSSProperties>({ top: '0px', left: '0px' })
// 上方放不下时翻到图标下方；箭头始终对准图标中心
const placeBelow = ref(false)
const arrowLeft = ref('50%')

function openTooltip() {
  tooltipRef.value?.removeAttribute('inert')
  show.value = true
  nextTick(updatePosition)
}

function closeTooltip() {
  // Remove teleported content from the browser's tab order immediately.
  tooltipRef.value?.setAttribute('inert', '')
  tooltipHovered = false
  tabOrigin = null
  show.value = false
}

function onEnter() {
  if (props.trigger !== 'hover') return
  triggerHovered = true
  openTooltip()
}

function onFocusIn() {
  if (props.trigger !== 'hover') return
  openTooltip()
}

function isInside(container: HTMLElement | null, target: EventTarget | null): boolean {
  return target instanceof Node && !!container?.contains(target)
}

// 悬停模式下指针在触发图标与提示框之间往返时保持打开，便于选中提示里的文字。
function onLeave(event: MouseEvent) {
  if (props.trigger !== 'hover') return
  triggerHovered = false
  if (isInside(tooltipRef.value, event.relatedTarget) || hasTooltipFocus(document.activeElement)) return
  closeTooltip()
}

function onTooltipEnter() {
  tooltipHovered = true
}

function onTooltipLeave(event: MouseEvent) {
  tooltipHovered = false
  if (props.trigger !== 'hover') return
  if (isInside(triggerRef.value, event.relatedTarget) || hasTooltipFocus(document.activeElement)) return
  closeTooltip()
}

function hasTooltipFocus(target: EventTarget | null): boolean {
  return isInside(triggerRef.value, target) || isInside(tooltipRef.value, target)
}

function onFocusOut(event: FocusEvent) {
  if (props.trigger !== 'hover' || triggerHovered || tooltipHovered || hasTooltipFocus(event.relatedTarget)) return
  closeTooltip()
}

function hasHiddenDisplay(element: HTMLElement): boolean {
  for (let current: HTMLElement | null = element; current; current = current.parentElement) {
    if (getComputedStyle(current).display === 'none') return true
  }
  return false
}

function tooltipTabStops() {
  const candidates = tooltipRef.value?.querySelectorAll<HTMLElement>(
    'a[href], button, input:not([type="hidden"]), select, textarea, [tabindex]'
  )
  return Array.from(candidates ?? []).filter((element) => (
    element.tabIndex >= 0 && !element.matches(':disabled') &&
    !element.closest('[hidden], [inert]') && getComputedStyle(element).visibility === 'visible' &&
    !hasHiddenDisplay(element)
  ))
}

function onTriggerTab(event: KeyboardEvent) {
  if (!show.value || props.trigger !== 'hover' || event.shiftKey || !(event.target instanceof HTMLElement)) return
  for (const stop of tooltipTabStops()) {
    stop.focus()
    if (document.activeElement !== stop) continue
    tabOrigin = event.target
    event.preventDefault()
    return
  }
}

function onTooltipTab(event: KeyboardEvent) {
  if (!tabOrigin?.isConnected) return
  const stops = tooltipTabStops()
  if (event.target !== (event.shiftKey ? stops[0] : stops.at(-1))) return
  // The tooltip lives at the end of body. Resume normal tab order at its trigger.
  if (event.shiftKey) event.preventDefault()
  tabOrigin.focus({ preventScroll: true })
  if (!event.shiftKey) closeTooltip()
}

function onClick(event: MouseEvent) {
  if (props.trigger !== 'click') return
  event.stopPropagation()
  if (show.value) {
    closeTooltip()
    return
  }
  openTooltip()
}

function onDocumentClick(event: MouseEvent) {
  if (props.trigger !== 'click' || !show.value) return
  const target = event.target as Node | null
  if (!target) return
  if (triggerRef.value?.contains(target) || tooltipRef.value?.contains(target)) return
  closeTooltip()
}

function onDocumentKeydown(event: KeyboardEvent) {
  if (show.value && event.key === 'Escape') {
    if (tabOrigin?.isConnected && isInside(tooltipRef.value, document.activeElement)) {
      tabOrigin.focus({ preventScroll: true })
    }
    closeTooltip()
  }
}

function onViewportChange() {
  if (!show.value) return
  updatePosition()
}

function updatePosition() {
  const el = triggerRef.value
  const tip = tooltipRef.value
  if (!el || !tip) return
  const rect = el.getBoundingClientRect()
  const { width, height } = tip.getBoundingClientRect()
  const gap = 8
  const viewportHeight = window.innerHeight
  const spaceAbove = rect.top - gap * 2
  const spaceBelow = viewportHeight - rect.bottom - gap * 2
  const content = tip.querySelector('[data-tooltip-content]')
  const hiddenHeight = content ? Math.max(0, content.scrollHeight - content.clientHeight) : 0
  // The pointer bridge extends outside the box and contributes to scrollHeight.
  const naturalHeight = height + hiddenHeight
  const fittedHeight = Math.min(naturalHeight, Math.max(0, spaceAbove, spaceBelow))
  const { left, top } = getTooltipPosition(
    rect,
    { width, height: fittedHeight },
    document.documentElement.clientWidth || window.innerWidth,
    viewportHeight,
    'top',
    gap,
  )
  placeBelow.value = top >= rect.bottom
  arrowLeft.value = `${rect.left + rect.width / 2 - left}px`
  const needsScroll = fittedHeight < naturalHeight
  tooltipStyle.value = {
    top: `${top}px`,
    left: `${left}px`,
    maxHeight: needsScroll ? `${fittedHeight}px` : '',
  }
}

onMounted(() => {
  document.addEventListener('click', onDocumentClick, true)
  document.addEventListener('keydown', onDocumentKeydown)
  window.addEventListener('resize', onViewportChange)
  window.addEventListener('scroll', onViewportChange, true)
})

onBeforeUnmount(() => {
  document.removeEventListener('click', onDocumentClick, true)
  document.removeEventListener('keydown', onDocumentKeydown)
  window.removeEventListener('resize', onViewportChange)
  window.removeEventListener('scroll', onViewportChange, true)
})
</script>

<template>
  <div
    ref="trigger"
    class="group relative ml-1 inline-flex items-center align-middle"
    @mouseenter="onEnter"
    @mouseleave="onLeave"
    @focusin="onFocusIn"
    @focusout="onFocusOut"
    @keydown.tab="onTriggerTab"
    @click="onClick"
  >
    <!-- Trigger Icon -->
    <slot name="trigger">
      <svg
        class="h-4 w-4 cursor-help text-gray-400 transition-colors hover:text-primary-600 dark:text-gray-500 dark:hover:text-primary-400"
        fill="none"
        viewBox="0 0 24 24"
        stroke="currentColor"
        stroke-width="2"
      >
        <path
          stroke-linecap="round"
          stroke-linejoin="round"
          d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z"
        />
      </svg>
    </slot>

    <!-- Teleport to body to escape modal overflow clipping -->
    <Teleport to="body">
      <!-- before: 伪元素朝触发图标延伸一段透明区域，盖住提示框与图标之间的空隙，让指针能连续移入提示框。 -->
      <div
        ref="tooltip"
        v-show="show"
        role="tooltip"
        :class="[
          'fixed z-[99999] flex flex-col rounded-lg bg-gray-900 p-3 text-xs leading-relaxed text-white shadow-xl ring-1 ring-white/10 selection:bg-primary-200 selection:text-gray-900 before:absolute before:inset-x-0 before:h-3 dark:bg-gray-800 dark:selection:bg-primary-200 dark:selection:text-gray-900',
          placeBelow ? 'before:bottom-full' : 'before:top-full',
          props.widthClass,
        ]"
        :style="tooltipStyle"
        @mouseenter="onTooltipEnter"
        @mouseleave="onTooltipLeave"
        @focusout="onFocusOut"
        @keydown.tab="onTooltipTab"
      >
        <button
          v-if="props.trigger === 'click'"
          type="button"
          class="absolute right-1.5 top-1.5 rounded p-1 text-gray-300 transition-colors hover:bg-white/10 hover:text-white"
          aria-label="Close"
          @click.stop="closeTooltip"
        >
          <svg class="h-3.5 w-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
            <path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12" />
          </svg>
        </button>
        <div data-tooltip-content class="min-h-0 overflow-y-auto">
          <slot>{{ content }}</slot>
        </div>
        <div
          :class="['absolute h-2 w-2 -translate-x-1/2 rotate-45 bg-gray-900 dark:bg-gray-800', placeBelow ? '-top-1' : '-bottom-1']"
          :style="{ left: arrowLeft }"
        ></div>
      </div>
    </Teleport>
  </div>
</template>
