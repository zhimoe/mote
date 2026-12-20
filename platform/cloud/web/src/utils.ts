import type { FileView, SessionView } from './types'

export function cx(...parts: Array<string | false | null | undefined>): string {
  return parts.filter(Boolean).join(' ')
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB']
  let value = bytes
  let i = 0
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024
    i++
  }
  return `${value >= 10 || i === 0 ? Math.round(value) : value.toFixed(1)} ${units[i]}`
}

export function formatDuration(ms?: number): string {
  if (!ms || ms < 0) return ''
  if (ms < 1000) return `${ms} ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms < 10_000 ? 1 : 0)} 秒`
  return `${Math.floor(ms / 60_000)} 分 ${Math.round((ms % 60_000) / 1000)} 秒`
}

export function parseDate(value?: string): Date | null {
  if (!value) return null
  const normalized = /Z$|[+-]\d\d:?\d\d$/.test(value) ? value : `${value}Z`
  const d = new Date(normalized)
  return Number.isNaN(d.getTime()) ? null : d
}

export function formatDateTime(value?: string): string {
  const d = parseDate(value)
  if (!d) return ''
  return d.toLocaleString('zh-CN', { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false })
}

export function formatClock(value?: string): string {
  const d = parseDate(value)
  if (!d) return ''
  return d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
}

export function relativeTime(value?: string): string {
  const d = parseDate(value)
  if (!d) return ''
  const diff = Date.now() - d.getTime()
  if (diff < 60_000) return '刚刚'
  if (diff < 3_600_000) return `${Math.floor(diff / 60_000)} 分钟前`
  if (diff < 86_400_000) return `${Math.floor(diff / 3_600_000)} 小时前`
  if (diff < 7 * 86_400_000) return `${Math.floor(diff / 86_400_000)} 天前`
  return d.toLocaleDateString('zh-CN', { month: 'short', day: 'numeric' })
}

export function sessionActivity(session: SessionView): Date {
  return parseDate(session.last_message_at || session.updated_at) || parseDate(session.created_at) || new Date(0)
}

export function groupSessions(sessions: SessionView[]): Array<{ label: string; items: SessionView[] }> {
  const now = new Date()
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime()
  const groups: Array<{ label: string; items: SessionView[] }> = [
    { label: '今天', items: [] },
    { label: '昨天', items: [] },
    { label: '最近 7 天', items: [] },
    { label: '更早', items: [] },
  ]
  for (const s of sessions) {
    const t = sessionActivity(s).getTime()
    if (t >= startOfToday) groups[0].items.push(s)
    else if (t >= startOfToday - 86_400_000) groups[1].items.push(s)
    else if (t >= startOfToday - 7 * 86_400_000) groups[2].items.push(s)
    else groups[3].items.push(s)
  }
  return groups.filter((g) => g.items.length > 0)
}

export const ATTACHMENT_MARKER = '\n\n[Workspace files uploaded for this message]'

export function stripAttachmentBlock(content: string): string {
  const idx = content.indexOf(ATTACHMENT_MARKER)
  return (idx >= 0 ? content.slice(0, idx) : content).trim()
}

export function extractAttachmentNames(content: string): string[] {
  const idx = content.indexOf(ATTACHMENT_MARKER)
  if (idx < 0) return []
  const block = content.slice(idx + ATTACHMENT_MARKER.length)
  const names: string[] = []
  for (const rawLine of block.split('\n')) {
    const line = rawLine.trim()
    const match = /^-\s+(.+?):\s+`(.+)`\s*$/.exec(line)
    if (match) names.push(match[1].trim())
  }
  return names
}

export function extensionOf(name: string): string {
  const idx = name.lastIndexOf('.')
  return idx > 0 ? name.slice(idx + 1).toLowerCase() : ''
}

export type FileKind = 'image' | 'pdf' | 'markdown' | 'table' | 'code' | 'text' | 'office' | 'archive' | 'other'

export function fileKind(contentType: string, name: string): FileKind {
  const ct = (contentType || '').toLowerCase()
  const ext = extensionOf(name)
  if (ct.startsWith('image/') || ['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg'].includes(ext)) return 'image'
  if (ct === 'application/pdf' || ext === 'pdf') return 'pdf'
  if (ct.includes('markdown') || ['md', 'markdown'].includes(ext)) return 'markdown'
  if (ct.includes('csv') || ct.includes('tab-separated') || ['csv', 'tsv'].includes(ext)) return 'table'
  if (['json', 'xml', 'yaml', 'yml', 'py', 'js', 'jsx', 'ts', 'tsx', 'sh', 'css', 'html', 'htm', 'log'].includes(ext)) return 'code'
  if (['doc', 'docx', 'xls', 'xlsx', 'ppt', 'pptx'].includes(ext) || ct.includes('officedocument') || ct.includes('msword') || ct.includes('ms-excel') || ct.includes('ms-powerpoint')) return 'office'
  if (['zip', 'tar', 'gz', 'tgz', 'rar', '7z'].includes(ext)) return 'archive'
  if (ct.startsWith('text/')) return 'text'
  return 'other'
}

export function isPreviewable(kind: FileKind): boolean {
  return ['image', 'pdf', 'markdown', 'table', 'code', 'text'].includes(kind)
}

export function fileTone(kind: FileKind): string {
  switch (kind) {
    case 'image':
      return 'rose'
    case 'pdf':
      return 'red'
    case 'markdown':
    case 'text':
      return 'green'
    case 'table':
      return 'emerald'
    case 'code':
      return 'violet'
    case 'office':
      return 'blue'
    case 'archive':
      return 'amber'
    default:
      return 'slate'
  }
}

export function filePillLabel(file: Pick<FileView, 'name' | 'content_type'>): string {
  const ext = extensionOf(file.name)
  if (ext) return ext.toUpperCase().slice(0, 5)
  return fileKind(file.content_type, file.name).toUpperCase().slice(0, 4)
}

export function toolDisplayName(name: string): string {
  if (name.startsWith('mcp__')) {
    const rest = name.slice(5)
    const idx = rest.indexOf('__')
    if (idx > 0) return `MCP · ${rest.slice(0, idx)} / ${rest.slice(idx + 2)}`
    return `MCP · ${rest}`
  }
  const map: Record<string, string> = {
    run_command: '运行命令',
    publish_artifact: '发布产物',
    load_skill: '加载技能',
    read_skill_resource: '读取技能资源',
    read_file: '读取文件',
    write_file: '写入文件',
    edit_file: '编辑文件',
    list_dir: '查看目录',
    glob: '查找文件',
    grep: '搜索内容',
    web_fetch: '抓取网页',
    web_search: '网页搜索',
    ask_question: '向用户提问',
    update_plan: '更新计划',
    spawn_agent: '委派子任务',
    browser: '浏览器操作',
  }
  return map[name] || name
}

export function initialOf(name: string, email: string): string {
  const source = (name || email || '?').trim()
  return source.slice(0, 1).toUpperCase()
}

export function stripFrontmatter(markdown: string): string {
  const normalized = markdown.replace(/\r\n/g, '\n')
  if (!normalized.startsWith('---\n')) return markdown
  const end = normalized.indexOf('\n---', 4)
  if (end < 0) return markdown
  return normalized.slice(end + 4).replace(/^\n+/, '')
}
