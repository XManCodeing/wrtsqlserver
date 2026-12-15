import type { ConnectivitySample } from '../types'

export const PROBE_INTERVAL_MS = 3_600_000
export const HISTORY_HOURS = 24

export interface ConnectivityBar {
  time: number
  state: 'success' | 'failure' | 'mixed' | 'unknown'
  sample?: ConnectivitySample
}

export function resultState(result?: { ok: boolean; mixed?: boolean }): ConnectivityBar['state'] {
  if (!result) return 'unknown'
  if (result.mixed) return 'mixed'
  return result.ok ? 'success' : 'failure'
}

/** 当前小时与前 23 个小时；后端已汇总各小时的成功和失败，缺测不补值。 */
export function connectivityBars(samples: ConnectivitySample[], now: number): ConnectivityBar[] {
  const lastHour = Math.floor(now / PROBE_INTERVAL_MS) * PROBE_INTERVAL_MS
  const firstHour = lastHour - (HISTORY_HOURS - 1) * PROBE_INTERVAL_MS
  const hours = new Map<number, ConnectivitySample>()
  for (const sample of samples) {
    if (!Number.isFinite(sample.checkedAt) || sample.checkedAt > now || sample.checkedAt < firstHour) continue
    const hour = Math.floor(sample.checkedAt / PROBE_INTERVAL_MS) * PROBE_INTERVAL_MS
    const previous = hours.get(hour)
    if (!previous || previous.checkedAt <= sample.checkedAt) hours.set(hour, sample)
  }
  return Array.from({ length: HISTORY_HOURS }, (_, index) => {
    const time = firstHour + index * PROBE_INTERVAL_MS
    const sample = hours.get(time)
    return { time, sample, state: resultState(sample) }
  })
}
