<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ArrowDown } from '@element-plus/icons-vue'
import { isIPv4 } from '../validation'
import { api, canExportCertificate } from '../api'
import { downloadCertificate, projectDraft, serverDrafts, stateLabel, type TunnelProject, type TunnelServerDraft } from '../composables/devTunnelState'
import { useDevTunnels } from '../composables/useDevTunnels'

const { status, readError, operationError, reading, busy, blocked, refresh, submit, visible } = useDevTunnels()
const filter = ref('')
const page = ref(1)
const filtered = computed(() => (status.value?.projects ?? []).filter(row =>
  `${row.name} ${row.domain} ${row.target} ${serverLabel(row)}`.toLowerCase().includes(filter.value.toLowerCase())))
const rows = computed(() => filtered.value.slice((page.value - 1) * 10, page.value * 10))
watch(() => filtered.value.length, n => { page.value = Math.min(page.value, Math.max(1, Math.ceil(n / 10))) })
const dialog = ref<'server' | 'project' | null>(null)
const draft = ref(projectDraft())
const servers = ref<TunnelServerDraft[]>(serverDrafts(undefined))
const token = ref('')
const validation = ref('')
const secureExport = canExportCertificate(window.isSecureContext, window.location)
const certificate = computed(() => {
  const value = status.value?.certExpiresAt
  if (!value) return '尚未生成'
  const until = Date.parse(value)
  return Number.isFinite(until) ? `${new Date(until).toLocaleString()} 到期` : '到期时间未知'
})
const serverOptions = computed(() => status.value?.servers ?? [])
const serverDisplay = computed(() => {
  const rows = serverOptions.value
  if (!rows.length) return status.value?.serverSet ? '已配置' : '未配置'
  return rows.map(item => `${item.name} ${item.server}`).join('、')
})
const currentDomain = computed(() => {
  if (!draft.value.id) return ''
  return status.value?.projects.find(item => item.id === draft.value.id)?.domain || ''
})
const configured = computed(() => !!status.value?.tokenSet && serverOptions.value.length > 0)
function serverLabel(row: TunnelProject) {
  const item = serverOptions.value.find(entry => entry.id === row.serverId)
  return item ? `${item.name} ${item.server}` : serverOptions.value.length ? '服务器未配置' : '未指定服务器'
}
function defaultServerId() { return serverOptions.value[0]?.id || '' }
const available = (row: TunnelProject) => row.targetAllowed ?? !!status.value?.targets.includes(row.target)
const targetOptions = computed(() => {
  const current = status.value
  if (!current) return []
  const saved = current.projects.filter(available).map(row => row.target)
  return [...new Set([...current.targets, ...saved])]
})
function suggestTargets(query: string) {
  const text = query.trim()
  return targetOptions.value.filter(value => value.includes(text)).map(value => ({ value }))
}
const targetHelp = computed(() => {
  const current = status.value
  if (!current?.runnerAvailable || !current.isolated) return '运行器或网络隔离未就绪，暂时只能保存项目。'
  if (current.targetLan) return `可手填 ${current.targetLan} 内的设备和端口，主机、网关和保留端口除外。保存不会开启隧道。`
  const target = draft.value.target.trim()
  return target && !current.targets.includes(target)
    ? '主机尚未允许此目标，可保存草稿，但无法测试或开启。'
    : '保存不会开启隧道。当前主机仅允许测试或开启预设目标。'
})
const canProbe = (row: TunnelProject) => !!(row.id && status.value?.runnerAvailable && status.value.isolated && available(row))
const isClosed = (row: TunnelProject) => ['closed', 'expired'].includes(row.state)
const canOpen = (row: TunnelProject) => canProbe(row) && configured.value &&
  Date.parse(status.value!.certExpiresAt) > Date.now() && !!row.domain && isClosed(row) &&
  serverOptions.value.some(item => item.id === (row.serverId || defaultServerId()))
const canClose = (row: TunnelProject) => !!status.value?.runnerAvailable && !isClosed(row) && row.state !== 'closing'
const canChangeServer = computed(() => !!status.value &&
  (status.value.runnerAvailable ? status.value.projects.every(isClosed) : status.value.projects.length === 0))
function expires(row: TunnelProject) {
  return Number.isFinite(row.expiresAt) && row.expiresAt > 0 ? new Date(row.expiresAt * 1000).toLocaleString() : '—'
}
function edit(row?: TunnelProject, copy = false) {
  draft.value = projectDraft(row, copy)
  if (!draft.value.serverId) draft.value.serverId = defaultServerId()
  validation.value = ''; operationError.value = ''; dialog.value = 'project'
}
function settings() {
  servers.value = serverDrafts(status.value?.servers)
  token.value = ''; validation.value = ''; operationError.value = ''; dialog.value = 'server'
}
function addServer() {
  if (servers.value.length >= 8) { validation.value = '最多保存 8 台隧道服务器。'; return }
  servers.value = [...servers.value, { name: '', server: '' }]
}
function removeServer(index: number) {
  servers.value = servers.value.filter((_, i) => i !== index)
  if (!servers.value.length) servers.value = [{ name: '', server: '' }]
}
function dismiss() { dialog.value = null; token.value = ''; validation.value = '' }
onUnmounted(() => { dismiss() })
async function save() {
  if (blocked.value) return
  let ok = false
  if (dialog.value === 'server') {
    const rows = servers.value.map(item => ({ ...item, name: item.name.trim(), server: item.server.trim() }))
    const filled = rows.filter(item => item.name || item.server || item.id)
    for (const item of filled) {
      if (!item.name) { validation.value = '请为每台服务器填写名称。'; return }
      if (!item.id && !item.server) { validation.value = '请填写 IPv4 地址和端口，例如 203.0.113.10:17001。'; return }
      if (item.server) {
        const [ip, port, extra] = item.server.split(':')
        if (extra !== undefined || !isIPv4(ip) || !/^[1-9]\d{0,4}$/.test(port) || Number(port) > 65535 ||
            /^(0\.|127\.|169\.254\.|22[4-9]\.|23\d\.)/.test(ip) || ip === '255.255.255.255') {
          validation.value = '服务器请填写公网 IPv4 地址和端口，例如 203.0.113.10:17001。'; return
        }
      }
    }
    validation.value = ''
    ok = await submit('save-server', () => api.saveTunnelServers(filled, token.value))
  } else if (dialog.value === 'project') {
    const input = { ...draft.value, name: draft.value.name.trim(), domain: draft.value.domain.trim(), target: draft.value.target.trim(), serverId: draft.value.serverId }
    if (!input.name) { validation.value = '请填写项目名称。'; return }
    if (!Number.isSafeInteger(input.durationMinutes) || input.durationMinutes < 1) {
      validation.value = '开启时长请填写正整数分钟。'; return
    }
    if (serverOptions.value.length && !serverOptions.value.some(item => item.id === input.serverId)) {
      validation.value = '请选择这台项目要推送到的服务器。'; return
    }
    const [ip, port, extra] = input.target.split(':')
    if (extra !== undefined || !isIPv4(ip) || !/^[1-9]\d{0,4}$/.test(port) || Number(port) > 65535 ||
        /^(0\.|127\.|169\.254\.|22[4-9]\.|23\d\.)/.test(ip) || ip === '255.255.255.255') {
      validation.value = '请填写 IPv4 地址和端口（1–65535），例如 192.168.10.57:11434。'; return
    }
    validation.value = ''
    ok = await submit('save-project', () => api.saveTunnelProject(input))
  }
  if (ok) { dismiss(); ElMessage.success('配置已保存') }
}
async function confirm(title: string, text: string) {
  try {
    await ElMessageBox.confirm(text, title, { type: 'warning', confirmButtonText: title, cancelButtonText: '取消' }); return true
  } catch { return false }
}
/** 固定点击时的配置版本，轮询和其他页面的改动均不能改变已确认的转发目的地。
 * @param row 点击时的项目快照。
 * @param action 本次项目操作。
 * @returns 操作确认或取消后结束。
 */
async function projectAction(row: TunnelProject, action: 'open' | 'close' | 'delete-project' | 'probe') {
  if (blocked.value) return
  const { id, openRevision } = row
  if (action === 'open' && !await confirm('开启隧道', `将 ${row.domain} 经 ${serverLabel(row)} 转发至 ${row.target}，限时 ${row.durationMinutes} 分钟。`)) return
  if (action === 'delete-project' && !await confirm('删除项目', `确定删除“${row.name}”？此操作无法恢复。`)) return
  const current = status.value?.projects.find(item => item.id === id)
  if (action === 'open' && (!openRevision || current?.openRevision !== openRevision)) {
    operationError.value = '隧道配置已变化，请核对后重新确认开启。'; return
  }
  if (!current || (action === 'probe' && (!canProbe(current) || row.target !== current.target)) ||
      (action === 'close' && !canClose(current)) || (action === 'delete-project' && !isClosed(current)) ||
      (action === 'open' && !canOpen(current))) {
    operationError.value = '当前状态不允许此操作，请核对项目与目标。'; return
  }
  const ok = await submit(`${action}:${id}`, () => action === 'open'
    ? api.openTunnelProject(id, openRevision)
    : api.tunnelProjectAction(action, id))
  if (ok) ElMessage.success(action === 'probe' ? '目标 TCP 端口可达；未验证网站或公网入口' : action === 'delete-project' ? '项目已删除' : '隧道状态已更新')
}
async function serviceAction(action: 'cert-generate' | 'cert-export') {
  if (blocked.value) return
  if (action === 'cert-generate' && !await confirm('生成证书', '这将生成一套新证书。如已有证书，远端需要同步更换。')) return
  if (action === 'cert-export' && (!secureExport || !await confirm('下载服务端证书', '文件含服务端私钥，请仅保存至受信任的位置。'))) return
  const ok = await submit(action, async () => {
    if (action === 'cert-export') {
      const bundle = await api.exportTunnelCertificate()
      if (visible()) downloadCertificate(bundle)
    } else return api.tunnelAction(action)
  })
  if (ok && visible()) ElMessage.success(action === 'cert-export' ? '已请求下载' : '请求已提交，请核对服务状态')
}
</script>

<template>
  <section>
    <header class="page-heading"><div><h1>开发隧道</h1><p>限时转发到允许的开发目标。项目可先保存，开启时才使用远端配置。</p></div>
      <el-button type="primary" :disabled="blocked" @click="edit()">新增项目</el-button>
    </header>
    <el-alert v-if="readError" type="warning" :closable="false" class="global-error" show-icon>
      <template #title>状态未确认：{{ readError }} <el-button link type="primary" :disabled="reading || !!busy" @click="refresh">刷新状态</el-button></template>
    </el-alert>
    <el-alert v-if="operationError && !dialog" :title="operationError" type="error" show-icon class="global-error" @close="operationError = ''" />
    <section v-loading="!status && reading" class="panel overview-section">
      <div class="section-heading"><h2>隧道服务</h2><div class="row-actions">
        <el-button link type="primary" :disabled="blocked || !canChangeServer" @click="settings">服务器设置</el-button>
        <el-button link type="primary" :disabled="blocked || !canChangeServer" @click="serviceAction('cert-generate')">生成证书</el-button>
        <el-tooltip :disabled="secureExport" content="需要受信任的 HTTPS 或本机页面"><span><el-button link type="primary" :disabled="blocked || !secureExport || !status?.certExpiresAt" @click="serviceAction('cert-export')">导出证书</el-button></span></el-tooltip>
      </div></div>
      <template v-if="status">
        <p class="server-line">服务器：<span class="server-value">{{ serverDisplay }}</span> · 令牌{{ status.tokenSet ? '已设置' : '未设置' }} · 证书可多台共享</p>
        <p class="field-help">运行器{{ status.runnerAvailable ? '可用' : '不可用' }} · 网络隔离{{ !status.runnerAvailable ? '未知' : status.isolated ? '已就绪' : '未就绪' }} · {{ !status.runnerAvailable || !status.isolated ? '目标权限未知' : status.targetLan ? `可自选目标：${status.targetLan}` : `${status.targets.length} 个预设目标` }} · 证书：{{ certificate }}</p>
      </template>
      <p v-else class="muted">{{ reading ? '正在获取状态…' : '暂无有效状态' }}</p>
    </section>
    <div class="panel table-panel">
      <div class="table-toolbar tunnel-fields"><el-input v-model="filter" class="search-input" clearable placeholder="搜索名称、域名、目标或服务器" aria-label="搜索开发项目" @input="page = 1" /><span class="muted toolbar-count">{{ status ? `${filtered.length} 个项目` : '项目数未知' }}</span></div>
      <el-table :data="rows" row-key="id">
        <el-table-column prop="name" label="项目名称" sortable min-width="120" show-overflow-tooltip />
        <el-table-column label="服务器" min-width="150"><template #default="{ row }"><div class="endpoint">{{ serverLabel(row) }}</div></template></el-table-column>
        <el-table-column label="域名 → 目标" min-width="190"><template #default="{ row }"><div class="endpoint">{{ row.domain || '域名未配置' }}</div><div class="endpoint muted">→ {{ row.target }}{{ !status?.runnerAvailable || !status.isolated ? '（许可未知）' : available(row) ? '' : '（目标未获准，仅草稿）' }}</div></template></el-table-column>
        <el-table-column label="状态" width="100"><template #default="{ row }"><el-tag :type="row.state === 'open' ? 'success' : 'info'" effect="plain">{{ stateLabel(row.state) }}</el-tag></template></el-table-column>
        <el-table-column label="时限 / 到期时间" min-width="150"><template #default="{ row }">{{ row.durationMinutes }} 分钟<div class="field-help">{{ expires(row) }}</div></template></el-table-column>
        <el-table-column label="操作" width="300" fixed="right"><template #default="{ row }"><div class="row-actions">
          <el-button v-if="!isClosed(row)" link type="danger" :loading="busy === `close:${row.id}`" :disabled="blocked || !canClose(row)" @click="projectAction(row, 'close')">{{ row.state === 'closing' ? '关闭中' : '关闭' }}</el-button>
          <el-button v-else link type="primary" :loading="busy === `open:${row.id}`" :disabled="blocked || !canOpen(row)" @click="projectAction(row, 'open')">开启</el-button>
          <el-button link type="primary" :loading="busy === `probe:${row.id}`" :disabled="blocked || !canProbe(row)" @click="projectAction(row, 'probe')">测 TCP</el-button>
          <el-button link type="primary" :disabled="blocked || !isClosed(row)" @click="edit(row)">编辑</el-button>
          <el-button link type="primary" :disabled="blocked" @click="edit(row, true)">复制</el-button>
          <el-button link type="danger" :disabled="blocked || !isClosed(row)" @click="projectAction(row, 'delete-project')">删除</el-button>
        </div></template></el-table-column>
        <template #empty><el-empty :description="!status ? '等待项目状态' : filter ? '没有符合条件的项目' : '暂无项目，保存后可测试目标'" :image-size="68" /></template>
      </el-table>
      <div class="pagination"><el-pagination v-model:current-page="page" :page-size="10" :total="filtered.length" layout="total, prev, pager, next" /></div>
    </div>
    <p class="field-help">仅测试运行器到目标端口的 TCP 连接；不检查网站健康或公网入口。关闭项目无需再次确认。</p>
    <el-dialog :model-value="!!dialog" :title="dialog === 'server' ? '隧道服务器设置' : draft.id ? '编辑项目' : '新增项目'" width="640px" :show-close="!busy" :close-on-click-modal="false" :close-on-press-escape="!busy" @update:model-value="!$event && dismiss()">
      <el-alert v-if="validation || operationError || readError" :title="validation || operationError || readError" type="error" :closable="false" show-icon />
      <el-form class="tunnel-fields" label-position="top" :disabled="!!busy" @submit.prevent="save">
        <template v-if="dialog === 'server'">
          <el-form-item label="服务器列表">
            <div v-for="(item, index) in servers" :key="item.id || `new-${index}`" class="server-row">
              <el-input v-model="item.name" placeholder="名称，如国内" />
              <el-input v-model="item.server" :placeholder="item.id ? '留空保留当前地址' : 'IPv4:端口，如 203.0.113.10:17001'" />
              <el-button link type="danger" :disabled="servers.length === 1 && !item.id && !item.name && !item.server" @click="removeServer(index)">删除</el-button>
            </div>
            <el-button link type="primary" @click="addServer">添加服务器</el-button>
            <div class="field-help">证书和令牌共用。每个项目开启时只连自己选中的那一台。主机策略用 <code>*:端口</code> 放行后，换 IP 不必再 SSH。界面只显示脱敏地址。</div>
          </el-form-item>
          <el-form-item label="访问令牌"><el-input v-model="token" type="password" autocomplete="new-password" :placeholder="status?.tokenSet ? '留空保留当前令牌' : '可稍后配置'" /></el-form-item>
        </template>
        <template v-else-if="dialog === 'project'">
          <el-form-item label="项目名称" required><el-input v-model="draft.name" /></el-form-item>
          <el-form-item label="隧道服务器">
            <el-select v-model="draft.serverId" :disabled="!serverOptions.length" placeholder="先在服务器设置里添加">
              <el-option v-for="item in serverOptions" :key="item.id" :label="`${item.name} ${item.server}`" :value="item.id" />
            </el-select>
            <div class="field-help">只推到这一台，不会同时发到其他服务器。域名解析也要指向对应 VPS。</div>
          </el-form-item>
          <el-form-item label="域名"><el-input v-model="draft.domain" :placeholder="currentDomain ? '留空保留当前域名' : '可先留空，开启前需填写域名'" />
            <div class="field-help"><span v-if="currentDomain">当前：{{ currentDomain }} · </span>多个项目可共用域名，同一域名一次只能开启一个项目。</div>
          </el-form-item>
          <div class="form-grid host-port">
            <el-form-item label="目标 IP:端口" required>
              <el-autocomplete v-model="draft.target" class="target-input" clearable :debounce="0"
                :fetch-suggestions="suggestTargets" :suffix-icon="targetOptions.length ? ArrowDown : undefined"
                placeholder="选择或输入，如 192.168.10.57:11434" @input="validation = ''" />
            </el-form-item>
            <el-form-item label="开启时长（分钟）" required><el-input-number v-model="draft.durationMinutes" :min="1" :precision="0" controls-position="right" /></el-form-item>
          </div>
          <p class="field-help compact-help">{{ targetHelp }}</p>
        </template>
      </el-form>
      <template #footer><el-button :disabled="!!busy" @click="dismiss">取消</el-button><el-button type="primary" :loading="!!busy" :disabled="blocked" @click="save">保存</el-button></template>
    </el-dialog>
  </section>
</template>

<style scoped>
.server-line { display: flex; flex-wrap: wrap; align-items: center; gap: 0 4px; }
.server-value { font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; }
.target-input, .tunnel-fields :deep(.el-select) { width: 100%; }
.server-row { display: grid; grid-template-columns: 140px minmax(0, 1fr) auto; gap: 8px; margin-bottom: 8px; align-items: center; }
.tunnel-fields :deep(.el-input__wrapper), .tunnel-fields :deep(.el-select__wrapper) {
  --el-input-focus-border-color: var(--app-border);
  --el-border-color-hover: var(--app-border);
  border: 1px solid var(--app-border);
  box-shadow: none !important;
  outline: none !important;
}
.tunnel-fields :deep(input:focus), .tunnel-fields :deep(.el-input-number:focus-within), .tunnel-fields :deep(.el-select__wrapper.is-focused) { outline: none; box-shadow: none; }
.tunnel-fields :deep(.el-input__wrapper:focus-within), .tunnel-fields :deep(.el-select__wrapper.is-focused) { background: var(--app-nav-active); }
</style>
