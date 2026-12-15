import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import ts from 'typescript'
import vm from 'node:vm'

// 在内存中编译纯状态函数，不生成文件，也不连接真实代理或数据库。
const source = readFileSync(new URL('../src/composables/connectivityState.ts', import.meta.url), 'utf8')
const { outputText } = ts.transpileModule(source, { compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ES2022 } })
const { connectivityBars, PROBE_INTERVAL_MS, resultState } = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`)
assert.equal(PROBE_INTERVAL_MS, 3_600_000)
const now = Date.UTC(2026, 10, 2, 10, 0, 30)
const hour = Math.floor(now / PROBE_INTERVAL_MS) * PROBE_INTERVAL_MS
const empty = connectivityBars([], now)
assert.equal(empty.length, 24)
assert.ok(empty.every(bar => bar.state === 'unknown'))
assert.equal(empty[0].time, hour - 23 * PROBE_INTERVAL_MS)
assert.equal(empty[23].time, hour)
const bars = connectivityBars([
  { checkedAt: hour + 2000, ok: false, latencyMs: 10000, error: 'timeout' },
  { checkedAt: hour + 1000, ok: true, latencyMs: 60 },
  { checkedAt: hour - 60000, ok: true, latencyMs: 100 },
], now)
assert.equal(bars[23].state, 'failure')
assert.equal(bars[23].sample.latencyMs, 10000)
assert.equal(bars[22].state, 'success')
assert.equal(bars[21].state, 'unknown')
const boundary = connectivityBars([
  { checkedAt: hour - 24 * PROBE_INTERVAL_MS, ok: true, latencyMs: 1 },
  { checkedAt: hour - 23 * PROBE_INTERVAL_MS, ok: false, latencyMs: 1 },
  { checkedAt: now + 1, ok: true, latencyMs: 1 },
  { checkedAt: NaN, ok: true, latencyMs: 1 },
], now)
assert.equal(boundary[0].state, 'failure')
assert.equal(boundary.filter(bar => bar.sample).length, 1)
const advanced = connectivityBars(boundary.flatMap(bar => bar.sample ? [bar.sample] : []), now + PROBE_INTERVAL_MS)
assert.ok(advanced.every(bar => bar.state === 'unknown'))
const staged = connectivityBars([
  { checkedAt: hour, ok: false, latencyMs: 500, automatic: true, proxy: { ok: true, latencyMs: 80 } },
  { checkedAt: hour - PROBE_INTERVAL_MS, ok: true, mixed: true, latencyMs: 100, proxy: { ok: true, mixed: true, latencyMs: 100 } },
], now)
assert.equal(staged[23].sample.proxy.ok, true)
assert.equal(staged[23].sample.automatic, true)
assert.equal(staged[23].state, 'failure')
assert.equal(staged[22].state, 'mixed')
assert.equal(resultState(staged[22].sample.proxy), 'mixed')
assert.equal(bars[23].sample.proxy, undefined)
// 执行页面与 composable 的实际点击路径，网络和确认框均使用替身。
const component = readFileSync(new URL('../src/components/MappingsPage.vue', import.meta.url), 'utf8')
const script = component.match(/<script setup lang="ts">([\s\S]*?)<\/script>/)[1]
const hook = readFileSync(new URL('../src/composables/useConnectivity.ts', import.meta.url), 'utf8')
const code = ts.transpileModule(`${hook}\n${script}`.replace(/^import .*$/gm, '').replace(/^export /gm, ''), {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.None },
}).outputText
let confirms = 0
let release
const calls = []
const context = vm.createContext({
  ref: value => ({ value }), computed: getter => ({ get value() { return getter() } }),
  watch() {}, onMounted() {}, onUnmounted() {}, defineProps: () => ({}), defineEmits: () => () => {},
  ElMessageBox: { confirm: async () => { confirms++; throw new Error('cancel') } },
  ElMessage: { success() {}, error() {} }, safeMessage: String, errorMessage: String,
  api: {
    testMapping(id) { calls.push(id); return new Promise(resolve => { release = resolve }) },
    async connectivity() { return { serverTime: now, histories: {} } },
  },
})
vm.runInContext(`${code}\nglobalThis.act = act;`, context)
for (const proxyId of ['', 'proxy']) {
  const record = { id: proxyId || 'direct', proxyId, name: 'db', enabled: true }
  const before = calls.length
  const pending = context.act(record, 'test')
  assert.equal(calls.length, before + 1, '点击后必须立即调用测试接口')
  assert.equal(calls.at(-1), record.id)
  await context.act(record, 'test')
  release({ ok: !!proxyId, latencyMs: 5 })
  await pending
  assert.equal(calls.length, before + 1, '连点或失败不能额外发起请求')
  assert.equal(confirms, 0)
}
await context.act({ id: 'direct' }, 'delete')
await context.act({ id: 'direct' }, 'toggle')
assert.equal(confirms, 2, '删除和启停仍需确认')
console.log('Connectivity history and one-click tests passed')
