<script setup lang="ts">
import { computed, ref } from 'vue'
import { safeMessage } from '../api'
import type { ConnectivitySample } from '../types'
import { connectivityBars, HISTORY_HOURS, resultState } from '../composables/connectivityState'

const props = defineProps<{ samples: ConnectivitySample[]; now: number; enabled: boolean; proxied: boolean; loading: boolean; probing: boolean }>()
const bars = computed(() => connectivityBars(props.samples, props.now))
const selected = ref(HISTORY_HOURS - 1)
const hovered = ref<'proxy' | 'target' | null>(null)
const tracks = computed(() => props.proxied
  ? [{ key: 'proxy', label: 'S5' }, { key: 'target', label: '目标' }] as const
  : [{ key: 'target', label: '直连' }] as const)
const activeBar = computed(() => bars.value[selected.value]!)
const measured = computed(() => bars.value.filter(bar => bar.sample))
const summary = computed(() => {
  if (props.probing) return '检测中'
  if (props.loading) return '加载中'
  const attempts = measured.value.reduce((n, bar) => n + (bar.sample?.attempts ?? 0), 0)
  const successes = measured.value.reduce((n, bar) => n + (bar.sample?.successes ?? 0), 0)
  if (attempts) return `转发建连成功 ${successes}/${attempts}`
  if (measured.value.length) return '仅有测试记录'
  return props.enabled ? '暂无数据' : '未启用'
})
const description = computed(() => {
  const bar = activeBar.value
  const time = new Date(bar.sample?.checkedAt ?? bar.time).toLocaleTimeString('zh-CN', { hour12: false })
  const result = hovered.value === 'proxy' ? bar.sample?.proxy : bar.sample
  const label = hovered.value === 'proxy' ? 'S5 建连与认证' : props.proxied ? '经 S5 连接目标（总耗时）' : '直连目标'
  if (!result) return `${time} · ${label} · 无记录`
  const source = bar.sample?.manual ? '手动测试' : bar.sample?.automatic ? '自动探测' : '实际转发'
  const prefix = result.mixed ? '本小时部分失败，最近一次：' : ''
  return `${prefix}${time} · ${source} · ${label} · ${result.ok ? '成功' : '失败'} · ${result.latencyMs} ms${result.error ? ` · ${safeMessage(result.error)}` : ''}`
})

/** 根据指针位置选择小时格；每条时间线仅使用一个浮层。
 * @param event 时间条上的指针事件。
 * @returns 无。
 */
function selectHour(event: MouseEvent): void {
  const rect = (event.currentTarget as HTMLElement).getBoundingClientRect()
  selected.value = Math.max(0, Math.min(HISTORY_HOURS - 1, Math.floor((event.clientX - rect.left) / rect.width * HISTORY_HOURS)))
}

/** 使用左右方向键查看相邻小时的状态。@param event 键盘事件。@returns 无。 */
function selectWithKeyboard(event: KeyboardEvent): void {
  if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return
  event.preventDefault()
  if (event.key === 'Home') selected.value = 0
  else if (event.key === 'End') selected.value = HISTORY_HOURS - 1
  else selected.value = Math.max(0, Math.min(HISTORY_HOURS - 1, selected.value + (event.key === 'ArrowLeft' ? -1 : 1)))
}
</script>

<template>
  <div class="connectivity-history">
    <div v-for="track in tracks" :key="track.key" class="connectivity-track">
      <span class="track-label">{{ track.label }}</span>
      <el-tooltip :content="description" :visible="hovered === track.key" placement="top" :show-after="0">
        <div class="connectivity-bars" tabindex="0" role="group"
          :aria-label="`${track.label}最近 24 小时，每格一小时。${summary}。左右方向键查看采样。${description}`"
          @mousemove="selectHour" @mouseenter="hovered = track.key" @mouseleave="hovered = null"
          @focus="hovered = track.key" @blur="hovered = null" @keydown="selectWithKeyboard">
          <span v-for="(bar, index) in bars" :key="bar.time" class="connectivity-bar"
            :class="[track.key === 'proxy' ? resultState(bar.sample?.proxy) : bar.state,
              { selected: hovered === track.key && index === selected }]" aria-hidden="true" />
        </div>
      </el-tooltip>
    </div>
    <div class="connectivity-axis"><span>{{ new Date(bars[0]!.time).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false }) }}</span><span>{{ summary }}</span><span>现在</span></div>
  </div>
</template>

<style scoped>
.connectivity-history { width: 100%; padding: 6px 0; }
.connectivity-track { display: grid; grid-template-columns: 26px minmax(0, 1fr); gap: 7px; align-items: center; }
.connectivity-track + .connectivity-track { margin-top: 5px; }
.track-label { color: var(--app-muted); font-size: 11px; line-height: 16px; }
.connectivity-bars { display: grid; grid-template-columns: repeat(24, minmax(0, 1fr)); gap: 2px; height: 16px; align-items: end; outline-offset: 3px; }
.connectivity-bars:focus-visible { outline: 1px solid var(--app-primary); }
.connectivity-bar { height: 100%; border-radius: 1px; background: var(--app-border); }
.connectivity-bar.success { background: var(--app-success); }
.connectivity-bar.mixed { background: var(--app-warning); height: 85%; }
.connectivity-bar.failure { background: var(--app-danger); height: 65%; }
.connectivity-bar.unknown { height: 35%; }
.connectivity-bar.selected { outline: 1px solid var(--app-text); outline-offset: 1px; }
.connectivity-axis { display: flex; justify-content: space-between; gap: 8px; margin: 3px 0 0 33px; color: var(--app-muted); font-size: 10px; line-height: 16px; font-variant-numeric: tabular-nums; }
</style>
