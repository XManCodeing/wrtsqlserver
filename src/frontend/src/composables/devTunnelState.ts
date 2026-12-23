import { canExportCertificate } from '../api'

export interface TunnelServerDraft {
  id?: string
  name: string
  server: string
}
export interface TunnelServer {
  id: string
  name: string
  server: string
}
export interface TunnelDraft {
  id?: string
  name: string
  domain: string
  target: string
  durationMinutes: number
  serverId: string
}
export interface TunnelProject extends TunnelDraft {
  id: string
  openRevision: string
  state: string
  expiresAt: number
  targetAllowed?: boolean
}
export interface TunnelStatus {
  server: string
  serverSet: boolean
  servers: TunnelServer[]
  tokenSet: boolean
  enabled: boolean
  runnerAvailable: boolean
  isolated: boolean
  targets: string[]
  targetLan?: string
  projects: TunnelProject[]
  certExpiresAt: string
}
export interface TunnelBundle { serverCert: string; serverKey: string; caCert: string }

/** 生成项目表单草稿。
 * @param row 已有项目；缺省为新建。
 * @param copy 为 true 时作为副本，不带项目 ID。
 * @returns 可编辑草稿；域名保持空，避免回填脱敏值。
 */
export function projectDraft(row?: TunnelProject, copy = false): TunnelDraft {
  if (!row) return { name: '', domain: '', target: '', durationMinutes: 30, serverId: '' }
  // Domain from status is display-redacted; never put it back into the save form.
  return { ...(copy ? {} : { id: row.id }), name: copy ? `${row.name} 副本` : row.name,
    domain: '', target: row.target, durationMinutes: row.durationMinutes, serverId: row.serverId || '' }
}

/** 把状态里的服务器转成设置表单行。
 * @param servers 已脱敏的服务器列表。
 * @returns 地址留空、保存时表示保留原值的草稿。
 */
export function serverDrafts(servers: TunnelServer[] | undefined): TunnelServerDraft[] {
  const rows = (servers ?? []).map(item => ({ id: item.id, name: item.name, server: '' }))
  return rows.length ? rows : [{ name: '', server: '' }]
}

export function stateLabel(state: string): string {
  switch (state) {
    case 'closed': return '已关闭'
    case 'open': return '已开启'
    case 'opening': return '开启中'
    case 'closing': return '关闭中'
    case 'expired': return '已到期'
    case 'error': return '异常'
    default: return '未知状态'
  }
}

/** 私钥仅进入用户明确请求的下载，不进入界面、存储或响应式状态。 */
export function downloadCertificate(bundle: TunnelBundle): void {
  if (!canExportCertificate(window.isSecureContext, window.location)) throw new Error('请在受信任的 HTTPS 或本机页面导出。')
  if (!bundle || ![bundle.serverCert, bundle.serverKey, bundle.caCert].every(value => typeof value === 'string' && value.length)) {
    throw new Error('证书材料不完整，未下载。')
  }
  const { serverCert, serverKey, caCert } = bundle
  const url = URL.createObjectURL(new Blob([JSON.stringify({ serverCert, serverKey, caCert }, null, 2)], { type: 'application/json' }))
  const link = document.createElement('a')
  try {
    link.href = url
    link.download = 'dev-tunnel-server-certificate.json'
    document.body.append(link)
    link.click()
  } finally {
    link.remove()
    window.setTimeout(() => URL.revokeObjectURL(url), 0)
  }
}
