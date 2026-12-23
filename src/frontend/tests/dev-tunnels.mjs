import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import ts from 'typescript'
import { ref, shallowRef, computed } from 'vue'

// Dependency-injected modules only: no live host, credentials, Vite or env loading.
function load(path, deps = {}, transform = s => s) {
  const text = transform(readFileSync(new URL(path, import.meta.url), 'utf8'))
  const { outputText } = ts.transpileModule(text, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } })
  const exports = {}
  new Function('require', 'exports', outputText)(name => deps[name], exports)
  return exports
}
const apiModule = load('../src/api.ts')
const { api, setCsrfToken, canExportCertificate } = apiModule
const state = load('../src/composables/devTunnelState.ts', { '../api': apiModule })
const http = hostname => ({ hostname, protocol: 'http:' })
for (const hostname of ['localhost', '[::1]', '127.0.0.1', '127.24.0.2']) assert.equal(canExportCertificate(true, http(hostname)), true)
for (const hostname of ['localhost.example', '10.1.1.1', '127.0.0.256', '127.1.2.3.example']) assert.equal(canExportCertificate(true, http(hostname)), false)
assert.equal(canExportCertificate(false, http('localhost')), false)
assert.equal(canExportCertificate(true, { hostname: '', protocol: 'file:' }), false)
assert.equal(canExportCertificate(true, { hostname: 'admin.example', protocol: 'https:' }), true)
const row = { id: 'p1', name: 'Docs', domain: 'do*s.example', target: '192.0.2.10:3000', durationMinutes: 30, serverId: 'legacy', openRevision: 'a'.repeat(64), state: 'open', expiresAt: 100 }
assert.deepEqual(state.projectDraft(row, true), { name: 'Docs 副本', domain: '', target: row.target, durationMinutes: 30, serverId: 'legacy' })
assert.deepEqual(state.projectDraft(row), { id: row.id, name: row.name, domain: '', target: row.target, durationMinutes: row.durationMinutes, serverId: 'legacy' })
assert.equal(state.stateLabel('__proto__'), '未知状态')
const snapshot = { enabled: false, server: '192.***.***.1:7000', serverSet: true, servers: [{ id: 'legacy', name: '默认', server: '192.***.***.1:7000' }], tokenSet: false, runnerAvailable: true, isolated: true, certExpiresAt: '', targets: [row.target], projects: [row] }
const calls = []
const bundle = { serverCert: 'mock-certificate', serverKey: 'mock-key', caCert: 'mock-ca' }
globalThis.window = { location: http('192.0.2.1'), isSecureContext: false, setTimeout, clearTimeout }
globalThis.fetch = async (path, options) => {
  calls.push({ path, ...options })
  const payload = path.endsWith('/cert-export') ? bundle : snapshot
  return { ok: true, status: 200, text: async () => JSON.stringify(payload) }
}
await assert.rejects(api.exportTunnelCertificate(), /HTTPS/)
assert.equal(calls.length, 0)
window.location = http('localhost'); window.isSecureContext = true
setCsrfToken('mock-csrf')
assert.deepEqual(await api.devTunnels(), snapshot); assert.deepEqual(await api.saveTunnelServer(''), snapshot); assert.deepEqual(await api.saveTunnelServer('192.0.2.1:7000', 'mock-token'), snapshot); assert.deepEqual(await api.saveTunnelServers([{ id: 'legacy', name: '默认', server: '' }], 'mock-token'), snapshot)
assert.equal('revealTunnelServer' in api, false)
const draft = state.projectDraft(row); assert.deepEqual(await api.saveTunnelProject(draft), snapshot)
assert.deepEqual(await api.openTunnelProject(row.id, row.openRevision), snapshot)
for (const action of ['close', 'probe', 'delete-project']) assert.deepEqual(await api.tunnelProjectAction(action, row.id), snapshot)
assert.deepEqual(await api.tunnelAction('cert-generate'), snapshot)
assert.deepEqual(await api.exportTunnelCertificate(), bundle)
assert.equal(calls[0].method, 'GET')
const actions = ['save-server', 'save-server', 'save-server', 'save-project', 'open', 'close', 'probe', 'delete-project', 'cert-generate', 'cert-export']
const bodies = [{ server: '' }, { server: '192.0.2.1:7000', token: 'mock-token' }, { servers: [{ id: 'legacy', name: '默认', server: '' }], token: 'mock-token' }, draft, { id: row.id, openRevision: row.openRevision }, ...Array(3).fill({ id: row.id }), {}, { confirm: true }]
calls.forEach((call, i) => {
  assert.equal(call.credentials, 'same-origin'); assert.equal(call.mode, 'same-origin'); assert.equal(call.redirect, 'error'); assert.equal(call.cache, 'no-store')
  assert.equal(call.path, '/api/dev-tunnels' + (i ? `/${actions[i - 1]}` : ''))
  if (i) { assert.equal(call.method, 'POST'); assert.equal(call.headers['X-CSRF-Token'], 'mock-csrf'); assert.deepEqual(JSON.parse(call.body), bodies[i - 1]) }
})
globalThis.fetch = async () => ({ ok: false, status: 422, text: async () => JSON.stringify({ error: 'mock-token mock-key' }) })
for (const operation of [api.exportTunnelCertificate, () => api.saveTunnelServer('', 'mock-token')]) {
  await assert.rejects(operation(), error => !error.message.includes('mock-') && error.message.includes('422'))
}
let clicked = 0, removed = 0, revoked = '', blob
const link = { click: () => clicked++, remove: () => removed++ }
globalThis.document = { createElement: () => link, body: { append() {} }, visibilityState: 'visible', addEventListener(_, fn) { this.listener = fn }, removeEventListener() { delete this.listener } }
URL.createObjectURL = value => { blob = value; return 'blob:mock' }; URL.revokeObjectURL = url => { revoked = url }
window.setTimeout = cb => cb()
state.downloadCertificate({ ...bundle, ignore: 'extra' })
assert.equal(clicked, 1); assert.equal(removed, 1); assert.equal(revoked, 'blob:mock'); assert.equal(link.download.endsWith('.json'), true)
assert.deepEqual(JSON.parse(await blob.text()), bundle)
assert.throws(() => state.downloadCertificate({}), /不完整/)

let mounted, unmounted, writes = 0
const pending = []
const mockApi = { devTunnels: () => new Promise((resolve, reject) => pending.push({ resolve, reject })) }
const lifecycle = { ref, shallowRef, computed, onMounted: cb => { mounted = cb }, onUnmounted: cb => { unmounted = cb } }
const { useDevTunnels } = load('../src/composables/useDevTunnels.ts', { vue: lifecycle, '../api': { api: mockApi, errorMessage: e => e.message } })
const model = useDevTunnels(); mounted()
const tick = async () => { await Promise.resolve(); await Promise.resolve() }
assert.equal(model.blocked.value, true)
pending.shift().resolve(snapshot); await tick(); assert.equal(model.blocked.value, false)
const slow = model.refresh(); assert.equal(pending.length, 1); await model.refresh(); assert.equal(pending.length, 1)
const uncertain = model.submit('save-project', async () => { writes++; throw new Error('lost response') })
await uncertain
assert.equal(model.blocked.value, true); assert.match(model.operationError.value, /核对最新状态/)
pending.shift().resolve({ ...snapshot, enabled: true }); await slow
assert.equal(model.status.value.enabled, false)
pending.shift().reject(new Error('disconnected')); await tick(); assert.equal(model.blocked.value, true)
await model.submit('save-project', async () => { writes++ }); assert.equal(writes, 1)
document.visibilityState = 'hidden'; document.listener(); await model.refresh(); assert.equal(pending.length, 0)
document.visibilityState = 'visible'; document.listener(); pending.shift().resolve(snapshot); await tick(); assert.equal(model.blocked.value, false)
const saved = { ...snapshot, projects: [{ ...row, state: 'closed' }] }
let finish
const write = model.submit('close:p1', () => new Promise(resolve => { finish = resolve }))
assert.equal(model.busy.value, 'close:p1'); assert.equal(model.blocked.value, true)
assert.equal(await model.submit('probe:p1', async () => { throw Error('must not send') }), false)
finish(saved); assert.equal(await write, true); assert.equal(model.status.value, saved)
assert.equal(model.blocked.value, false); assert.equal(pending.length, 0, 'successful POST directly adopts the confirmed snapshot')
for (const openRevision of [undefined, '', 'broken']) {
  const invalid = { ...snapshot, projects: [{ ...row, openRevision }] }
  assert.equal(await model.submit('save-project', async () => invalid), false, 'missing or malformed confirmation must block opening')
  assert.equal(model.blocked.value, true)
  pending.shift().resolve(snapshot); await tick()
}
assert.equal(await model.submit('probe:p1', async () => ({ ok: true })), false, 'probe is not an {ok} response')
assert.equal(model.blocked.value, true); pending.shift().resolve(snapshot); await tick()
const last = model.refresh(); unmounted(); pending.shift().resolve({ ...snapshot, enabled: true }); await last
assert.equal(model.status.value.enabled, false); assert.equal(document.listener, undefined)

// Exercise the actual dialog handlers without mounting a browser application.
const alerts = [], posts = [], cleanup = []
let fail = false
const mock = {
  saveTunnelProject: async input => { posts.push(input); if (fail) throw Error('failed') },
  saveTunnelServer: async () => { if (fail) throw Error('failed') },
  saveTunnelServers: async servers => { posts.push(servers); if (fail) throw Error('failed') },
  openTunnelProject: async (id, openRevision) => posts.push({ id, openRevision }),
  tunnelProjectAction: async action => posts.push(action),
}
const localModel = { ...model, status: ref({ ...snapshot }), blocked: ref(false), busy: ref(''), visible: () => true,
  submit: async (_, cb) => { try { await cb(); return true } catch { return false } } }
const handlers = load('../src/components/DevTunnelsPage.vue', {
  vue: { ref, computed, watch() {}, onUnmounted: fn => cleanup.push(fn) }, '../api': { api: mock, canExportCertificate },
  '../validation': load('../src/validation.ts'),
  '../composables/devTunnelState': state, '../composables/useDevTunnels': { useDevTunnels: () => localModel },
  'element-plus': {
    ElMessage: { success() {}, error() {} },
    ElMessageBox: { confirm: async (...args) => alerts.push(args) },
  },
}, src => src.match(/<script setup lang="ts">([\s\S]+?)<\/script>/)[1] + '\nexport { settings, edit, draft, dialog, servers, removeServer, token, dismiss, save, projectAction, canOpen, canProbe, canClose, isClosed, serverDisplay, currentDomain, suggestTargets, targetHelp, validation }')
assert.equal(handlers.serverDisplay.value, '默认 192.***.***.1:7000')
assert.equal(handlers.revealServer, undefined)
handlers.edit(row); assert.equal(handlers.draft.value.domain, ''); assert.equal(handlers.draft.value.serverId, 'legacy'); assert.equal(handlers.currentDomain.value, 'do*s.example')
handlers.edit(row, true); assert.equal(posts.filter(p => typeof p === 'object' && p.name).length, 0); await handlers.save(); assert.equal(posts.filter(p => typeof p === 'object' && p.name).length, 1)
assert.equal(posts.find(p => p?.name)?.domain, ''); assert.equal(posts.find(p => p?.name)?.id, undefined); assert.equal(handlers.dialog.value, null)
handlers.edit(row, true); handlers.draft.value.domain = 'copy.example'; fail = true; await handlers.save(); assert.equal(handlers.dialog.value, 'project'); assert.equal(handlers.draft.value.domain, 'copy.example')
fail = false; await handlers.save(); assert.equal(handlers.dialog.value, null); assert.equal(posts.at(-1).id, undefined); assert.equal(posts.includes('probe'), false)
handlers.settings(); handlers.token.value = 'fake'; handlers.servers.value[0].name = '国内'; handlers.servers.value[0].server = '192.0.2.1:7000'; fail = true; await handlers.save()
assert.equal(handlers.servers.value[0].server, '192.0.2.1:7000'); assert.equal(handlers.token.value, 'fake'); handlers.dismiss(); assert.equal(handlers.token.value, '')
await handlers.projectAction(row, 'close'); assert.equal(alerts.length, 0); assert.equal(posts.at(-1), 'close')
const closed = { ...row, state: 'closed', domain: '' }
localModel.status.value = { ...snapshot, projects: [closed] }
assert.equal(handlers.canProbe(closed), true, 'no VPS, gate, domain or certificate required')
assert.equal(handlers.canOpen(closed), false); await handlers.projectAction(closed, 'probe'); assert.equal(posts.at(-1), 'probe')
assert.equal(handlers.canProbe(state.projectDraft(closed, true)), false, 'unsaved copy has no ID')
for (const missing of [{ isolated: false }, { runnerAvailable: false }, { targets: [] }]) {
  localModel.status.value = { ...snapshot, ...missing, projects: [closed] }; const count = posts.length
  assert.equal(handlers.canProbe(closed), false); await handlers.projectAction(closed, 'probe'); assert.equal(posts.length, count)
}
localModel.status.value = { ...snapshot, enabled: true, tokenSet: true, certExpiresAt: '2099-12-10T00:00:00Z' }
for (const [stateName, canOpen, canClose, editable] of [['closed', true, false, true], ['expired', true, false, true], ['opening', false, true, false], ['open', false, true, false], ['closing', false, false, false], ['unknown', false, true, false]]) {
  const project = { ...row, state: stateName }; assert.equal(handlers.canOpen(project), canOpen); assert.equal(handlers.canClose(project), canClose); assert.equal(handlers.isClosed(project), editable)
}
assert.equal(handlers.canOpen(closed), false, 'cannot open a copied project without its own domain')
handlers.edit()
handlers.draft.value.name = 'Model'
const count = posts.length
for (const bad of ['localhost:11434', 'http://192.168.10.57:80', '192.168.10.256:80', '127.0.0.1:80', '192.168.10.57',
  '192.168.10.57:0', '192.168.10.57:65536', '192.168.10.57:080', '192.168.10.57:80:']) {
  handlers.draft.value.target = bad
  await handlers.save()
  assert.match(handlers.validation.value, /IPv4/); assert.equal(posts.length, count)
}
const manual = { ...row, target: '192.168.10.57:11434', state: 'closed', targetAllowed: true, durationMinutes: 10080 }
handlers.draft.value.target = ` ${manual.target} `
assert.match(handlers.targetHelp.value, /草稿/)
for (const minutes of [0, -1, 1.5, null, Number.MAX_SAFE_INTEGER + 1]) {
  handlers.draft.value.durationMinutes = minutes
  await handlers.save()
  assert.match(handlers.validation.value, /正整数/); assert.equal(posts.length, count)
}
handlers.draft.value.durationMinutes = manual.durationMinutes
await handlers.save()
assert.equal(posts.at(-1).durationMinutes, 10080)
assert.equal(posts.at(-1).target, manual.target); assert.equal(posts.length, count + 1)
assert.equal(handlers.canProbe({ ...manual, targetAllowed: undefined }), false, 'old snapshot: only presets')
localModel.status.value = { ...localModel.status.value, targetLan: '192.168.10.0/24', projects: [manual, row] }
assert.match(handlers.targetHelp.value, /192\.168\.10\.0\/24/)
assert.deepEqual(handlers.suggestTargets(''), [{ value: row.target }, { value: manual.target }])
assert.deepEqual(handlers.suggestTargets('11434'), [{ value: manual.target }])
assert.equal(handlers.canProbe(manual), true); assert.equal(handlers.canOpen(manual), true)
assert.equal(handlers.canProbe({ ...row, targetAllowed: false }), false, 'server decision overrides presets')
await handlers.projectAction(manual, 'probe'); await handlers.projectAction(manual, 'open')
assert.match(alerts.at(-1)[0], /10080 分钟/)
assert.deepEqual(posts.slice(-2), ['probe', { id: manual.id, openRevision: manual.openRevision }])
// A poll can replace the snapshot while the confirmation dialog is still on screen.
// Even indistinguishable masked endpoints must require another explicit confirmation.
const beforeChange = posts.length
const opening = handlers.projectAction(manual, 'open')
const changed = { ...manual, openRevision: 'b'.repeat(64) }
localModel.status.value = { ...localModel.status.value, projects: [changed] }
await opening
assert.equal(posts.length, beforeChange)
assert.match(localModel.operationError.value, /重新确认/)
await handlers.projectAction(changed, 'open')
assert.deepEqual(posts.at(-1), { id: manual.id, openRevision: changed.openRevision })
assert.equal(posts.length, beforeChange + 1)
handlers.settings(); handlers.removeServer(0); await handlers.save()
assert.deepEqual(posts.at(-1), [], 'deleting the only relay submits an explicit empty list')
cleanup.forEach(fn => fn())
console.log('Dev tunnels: backend-redacted server/domain display, isolated TCP probe, confirmed POST snapshots, transition guards, secure export, copy and recovery passed')
