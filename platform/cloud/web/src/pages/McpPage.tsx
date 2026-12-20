import { useEffect, useState } from 'react'
import {
  AlertCircle,
  CheckCircle2,
  ChevronDown,
  Clock,
  KeyRound,
  Loader2,
  Pencil,
  Plug,
  Plus,
  Server,
  Sparkles,
  Trash2,
  Wrench,
  X,
  Zap,
} from 'lucide-react'
import { mcpApi } from '../api'
import type { MCPTestResult, MCPView } from '../types'
import { Modal } from '../components/Modal'
import { PageHeading, SettingsTabs, Switch, EmptyState } from '../components/Primitives'
import { useAuth } from '../context/AuthContext'
import { useToast } from '../context/ToastContext'
import { cx, formatDateTime } from '../utils'

type KVRow = { key: string; value: string; existing?: boolean }

type MCPForm = {
  name: string
  slug: string
  transport: 'http' | 'stdio'
  url: string
  command: string
  argsText: string
  headers: KVRow[]
  env: KVRow[]
  enabled: boolean
  require_confirmation: boolean
  timeout_sec: number
}

const emptyForm = (): MCPForm => ({
  name: '',
  slug: '',
  transport: 'http',
  url: '',
  command: '',
  argsText: '',
  headers: [{ key: 'Authorization', value: '' }],
  env: [],
  enabled: true,
  require_confirmation: false,
  timeout_sec: 20,
})

export default function McpPage() {
  const { capabilities } = useAuth()
  const { toast, success, error: toastError } = useToast()
  const [servers, setServers] = useState<MCPView[]>([])
  const [stdioEnabled, setStdioEnabled] = useState(false)
  const [loading, setLoading] = useState(true)
  const [formOpen, setFormOpen] = useState(false)
  const [editing, setEditing] = useState<MCPView | null>(null)
  const [form, setForm] = useState<MCPForm>(emptyForm())
  const [saving, setSaving] = useState(false)
  const [formError, setFormError] = useState('')
  const [testing, setTesting] = useState<Record<string, boolean>>({})
  const [results, setResults] = useState<Record<string, MCPTestResult>>({})
  const [deleteTarget, setDeleteTarget] = useState<MCPView | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [toggling, setToggling] = useState<Record<string, boolean>>({})
  const [expanded, setExpanded] = useState<Record<string, boolean>>({})

  const load = async () => {
    try {
      const data = await mcpApi.list()
      setServers(data.servers || [])
      setStdioEnabled(!!data.stdio_enabled)
    } catch (err) {
      toastError(err instanceof Error ? err.message : '加载 MCP 列表失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    load()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const openCreate = (preset?: Partial<MCPForm>) => {
    setEditing(null)
    setForm({ ...emptyForm(), ...(preset || {}) })
    setFormError('')
    setFormOpen(true)
  }

  const openEdit = (m: MCPView) => {
    setEditing(m)
    setForm({
      name: m.name,
      slug: m.slug,
      transport: m.transport === 'stdio' ? 'stdio' : 'http',
      url: m.url || '',
      command: m.command || '',
      argsText: (m.args || []).join('\n'),
      headers: (m.header_keys || []).length ? m.header_keys.map((k) => ({ key: k, value: '', existing: true })) : [{ key: '', value: '' }],
      env: (m.env_keys || []).map((k) => ({ key: k, value: '', existing: true })),
      enabled: m.enabled,
      require_confirmation: m.require_confirmation,
      timeout_sec: m.timeout_sec || 20,
    })
    setFormError('')
    setFormOpen(true)
  }

  const setRow = (field: 'headers' | 'env', idx: number, patch: Partial<KVRow>) => {
    setForm((prev) => ({ ...prev, [field]: prev[field].map((row, i) => (i === idx ? { ...row, ...patch } : row)) }))
  }

  const submitForm = async () => {
    setFormError('')
    if (!form.name.trim()) {
      setFormError('请填写展示名称')
      return
    }
    if (form.transport === 'http') {
      if (!/^https?:\/\//i.test(form.url.trim())) {
        setFormError('请填写以 http:// 或 https:// 开头的 MCP 地址')
        return
      }
    } else if (!form.command.trim()) {
      setFormError('请填写 stdio 启动命令')
      return
    }
    const toMap = (rows: KVRow[]) => {
      const out: Record<string, string> = {}
      for (const row of rows) {
        const key = row.key.trim()
        if (!key) continue
        out[key] = row.value
      }
      return out
    }
    const payload = {
      name: form.name.trim(),
      slug: form.slug.trim(),
      transport: form.transport,
      url: form.url.trim(),
      command: form.command.trim(),
      args: form.argsText
        .split('\n')
        .map((s) => s.trim())
        .filter(Boolean),
      headers: form.transport === 'http' ? toMap(form.headers) : {},
      env: form.transport === 'stdio' ? toMap(form.env) : {},
      enabled: form.enabled,
      require_confirmation: form.require_confirmation,
      timeout_sec: Number(form.timeout_sec) || 20,
    }
    setSaving(true)
    try {
      if (editing) {
        await mcpApi.update(editing.id, payload)
        success(`MCP 服务「${payload.name}」已更新`)
      } else {
        const created = await mcpApi.create(payload)
        success(`MCP 服务「${created.name}」已添加`)
      }
      setFormOpen(false)
      await load()
    } catch (err) {
      setFormError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setSaving(false)
    }
  }

  const testServer = async (m: MCPView) => {
    setTesting((prev) => ({ ...prev, [m.id]: true }))
    try {
      const result = await mcpApi.test(m.id)
      setResults((prev) => ({ ...prev, [m.id]: result }))
      if (result.ok) {
        success(result.tools.length ? `连接成功，发现 ${result.tools.length} 个工具（${result.latency_ms} ms）` : `连接成功，但服务未提供工具（${result.latency_ms} ms）`)
      } else {
        toastError(result.error || 'MCP 连接失败')
      }
      await load()
    } catch (err) {
      toastError(err instanceof Error ? err.message : '测试失败')
    } finally {
      setTesting((prev) => ({ ...prev, [m.id]: false }))
    }
  }

  const toggleServer = async (m: MCPView, enabled: boolean) => {
    setToggling((prev) => ({ ...prev, [m.id]: true }))
    setServers((prev) => prev.map((s) => (s.id === m.id ? { ...s, enabled } : s)))
    try {
      const payload = {
        name: m.name,
        slug: m.slug,
        transport: m.transport,
        url: m.url || '',
        command: m.command || '',
        args: m.args || [],
        headers: Object.fromEntries((m.header_keys || []).map((k) => [k, ''])),
        env: Object.fromEntries((m.env_keys || []).map((k) => [k, ''])),
        enabled,
        require_confirmation: m.require_confirmation,
        timeout_sec: m.timeout_sec,
      }
      const updated = await mcpApi.update(m.id, payload)
      setServers((prev) => prev.map((s) => (s.id === m.id ? updated : s)))
    } catch (err) {
      setServers((prev) => prev.map((s) => (s.id === m.id ? { ...s, enabled: !enabled } : s)))
      toastError(err instanceof Error ? err.message : '更新失败')
    } finally {
      setToggling((prev) => ({ ...prev, [m.id]: false }))
    }
  }

  const confirmDelete = async () => {
    if (!deleteTarget) return
    setDeleting(true)
    try {
      await mcpApi.remove(deleteTarget.id)
      setServers((prev) => prev.filter((s) => s.id !== deleteTarget.id))
      success(`已删除 MCP 服务「${deleteTarget.name}」`)
      setDeleteTarget(null)
    } catch (err) {
      toastError(err instanceof Error ? err.message : '删除失败')
    } finally {
      setDeleting(false)
    }
  }

  const demoUrl = capabilities?.demo_mcp_url || ''

  return (
    <div className="settings-page">
      <PageHeading
        title="MCP 服务"
        description="连接远程 Model Context Protocol 服务，把外部工具安全地开放给 Agent。请求头与密钥会加密保存，且不会回传到浏览器。"
        actions={
          <button type="button" className="btn btn-primary" onClick={() => openCreate()}>
            <Plus size={16} /> 添加 MCP
          </button>
        }
      />
      <SettingsTabs />

      {demoUrl && (
        <div className="demo-tip">
          <span className="demo-tip-icon">
            <Sparkles size={17} />
          </span>
          <div className="demo-tip-text">
            <strong>本地演示 MCP 已就绪</strong>
            <span>
              地址 <code>{demoUrl}</code>，提供 <code>get_weather</code> 与 <code>lookup_exchange_rate</code> 工具。添加后可在对话里说「查询深圳天气」体验。
            </span>
          </div>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={() => openCreate({ name: '演示工具 Weather', slug: 'demo-tools', transport: 'http', url: demoUrl })}
          >
            一键填入
          </button>
        </div>
      )}

      {loading ? (
        <div className="cards-loading">
          <Loader2 size={20} className="spin" /> 加载中…
        </div>
      ) : servers.length === 0 ? (
        <EmptyState
          icon={<Plug size={26} />}
          title="还没有配置 MCP 服务"
          description="添加一个 Streamable HTTP MCP 服务地址即可在对话中调用它的工具。本地演示环境提供了一键填入的示例服务。"
          action={
            <button type="button" className="btn btn-primary btn-sm" onClick={() => openCreate()}>
              <Plus size={15} /> 添加第一个 MCP
            </button>
          }
        />
      ) : (
        <div className="mcp-list">
          {servers.map((m) => {
            const isTesting = !!testing[m.id]
            const result = results[m.id]
            const status =
              m.last_status === 'connected'
                ? { tone: 'ok', label: `已连接 · ${m.last_tool_count} 个工具` }
                : m.last_status === 'error'
                  ? { tone: 'err', label: '连接失败' }
                  : { tone: 'idle', label: '尚未测试' }
            const isOpen = !!expanded[m.id]
            return (
              <article key={m.id} className={cx('mcp-card', !m.enabled && 'is-disabled')}>
                <div className="mcp-card-main">
                  <span className={cx('entity-icon', m.transport === 'stdio' ? 'violet' : 'blue')}>
                    {m.transport === 'stdio' ? <Server size={19} /> : <Plug size={19} />}
                  </span>
                  <div className="mcp-info">
                    <div className="mcp-title-row">
                      <span className="entity-name">{m.name}</span>
                      <span className="tag tag-muted">{m.transport === 'http' ? 'HTTP' : 'STDIO'}</span>
                      <code className="mcp-slug">{m.slug}</code>
                      <span className={cx('mcp-status', `mcp-status-${status.tone}`)}>
                        {status.tone === 'ok' ? <CheckCircle2 size={13} /> : status.tone === 'err' ? <AlertCircle size={13} /> : <Clock size={13} />}
                        {status.label}
                      </span>
                    </div>
                    <div className="mcp-endpoint" title={m.url || m.command}>
                      {m.transport === 'http' ? m.url : [m.command, ...(m.args || [])].join(' ')}
                    </div>
                    <div className="mcp-meta">
                      {m.require_confirmation ? <span className="meta-chip">调用前需确认</span> : <span className="meta-chip">自动执行</span>}
                      <span className="meta-chip">超时 {m.timeout_sec}s</span>
                      {m.header_keys.length > 0 && (
                        <span className="meta-chip">
                          <KeyRound size={12} /> {m.header_keys.length} 个请求头
                        </span>
                      )}
                      {m.env_keys.length > 0 && (
                        <span className="meta-chip">
                          <KeyRound size={12} /> {m.env_keys.length} 个环境变量
                        </span>
                      )}
                      {m.last_tested_at && <span className="meta-chip">测试于 {formatDateTime(m.last_tested_at)}</span>}
                    </div>
                    {m.last_status === 'error' && m.last_error && <div className="mcp-error-line">{m.last_error}</div>}
                    {result && (
                      <div className={cx('mcp-test-result', result.ok ? 'ok' : 'err')}>
                        {result.ok ? (
                          <>
                            <div className="mcp-test-head">
                              <CheckCircle2 size={15} /> 连接成功 · {result.latency_ms} ms · {result.tools.length} 个工具
                            </div>
                            {result.tools.length > 0 && (
                              <div className="mcp-tools">
                                {result.tools.map((t) => (
                                  <div key={t.name} className="mcp-tool-row">
                                    <span className="mcp-tool-name">
                                      <Wrench size={12} /> {t.name}
                                    </span>
                                    <span className="mcp-tool-desc">{t.description || '暂无描述'}</span>
                                  </div>
                                ))}
                              </div>
                            )}
                          </>
                        ) : (
                          <div className="mcp-test-head">
                            <AlertCircle size={15} /> 连接失败：{result.error}
                          </div>
                        )}
                      </div>
                    )}
                  </div>
                  <div className="mcp-controls">
                    <Switch checked={m.enabled} onChange={(v) => toggleServer(m, v)} disabled={!!toggling[m.id]} label={`启用 ${m.name}`} />
                  </div>
                </div>
                <div className="mcp-card-footer">
                  <button type="button" className="btn btn-ghost btn-sm" onClick={() => setExpanded((prev) => ({ ...prev, [m.id]: !isOpen }))}>
                    <ChevronDown size={14} className={cx('chev', isOpen && 'open')} /> 详情
                  </button>
                  <div className="mcp-footer-right">
                    {m.transport === 'http' ? (
                      <button type="button" className="btn btn-soft btn-sm" onClick={() => testServer(m)} disabled={isTesting}>
                        {isTesting ? <Loader2 size={14} className="spin" /> : <Zap size={14} />}
                        {isTesting ? '测试中…' : '测试连接'}
                      </button>
                    ) : (
                      <span className="mcp-stdio-hint">stdio MCP 在会话沙箱内启动</span>
                    )}
                    <button type="button" className="btn btn-ghost btn-sm" onClick={() => openEdit(m)}>
                      <Pencil size={14} /> 编辑
                    </button>
                    <button type="button" className="btn btn-ghost btn-sm btn-danger-text" onClick={() => setDeleteTarget(m)}>
                      <Trash2 size={14} /> 删除
                    </button>
                  </div>
                </div>
                {isOpen && (
                  <div className="mcp-detail">
                    <div>
                      <span className="mcp-detail-label">服务标识</span>
                      <code>{m.slug}</code>
                    </div>
                    <div>
                      <span className="mcp-detail-label">工具名前缀</span>
                      <code>mcp__{m.slug}__&lt;tool&gt;</code>
                    </div>
                    <div>
                      <span className="mcp-detail-label">凭据</span>
                      {m.header_keys.length + m.env_keys.length === 0
                        ? '未配置请求头 / 环境变量'
                        : `已加密保存：${[...m.header_keys, ...m.env_keys].join('、')}`}
                    </div>
                    <div>
                      <span className="mcp-detail-label">创建时间</span>
                      {formatDateTime(m.created_at)}
                    </div>
                  </div>
                )}
              </article>
            )
          })}
        </div>
      )}

      <Modal
        open={formOpen}
        onClose={() => !saving && setFormOpen(false)}
        title={editing ? `编辑 MCP · ${editing.name}` : '添加 MCP 服务'}
        subtitle="支持远程 Streamable HTTP MCP；凭据使用 AES-256-GCM 加密存储，界面不会回显已保存的密钥。"
        size="lg"
        footer={
          <>
            <button type="button" className="btn btn-ghost" onClick={() => setFormOpen(false)} disabled={saving}>
              取消
            </button>
            <button type="button" className="btn btn-primary" onClick={submitForm} disabled={saving}>
              {saving ? <Loader2 size={15} className="spin" /> : <CheckCircle2 size={15} />}
              {editing ? '保存修改' : '添加服务'}
            </button>
          </>
        }
      >
        <div className="form-grid">
          {formError && <div className="inline-note error">{formError}</div>}
          <div className="form-row-2">
            <label className="field">
              <span className="field-label">展示名称 *</span>
              <input className="input" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} placeholder="例如：天气工具" maxLength={80} />
            </label>
            <label className="field">
              <span className="field-label">服务标识（slug）</span>
              <input
                className="input"
                value={form.slug}
                onChange={(e) => setForm({ ...form, slug: e.target.value.toLowerCase() })}
                placeholder="留空自动生成，例如 weather"
                maxLength={48}
              />
              <span className="field-hint">小写字母、数字和连字符；工具名形如 mcp__{form.slug || 'slug'}__tool</span>
            </label>
          </div>
          <div className="field">
            <span className="field-label">传输方式</span>
            <div className="segmented">
              <button type="button" className={cx('segment', form.transport === 'http' && 'active')} onClick={() => setForm({ ...form, transport: 'http' })}>
                <Plug size={14} /> Streamable HTTP
              </button>
              <button
                type="button"
                className={cx('segment', form.transport === 'stdio' && 'active')}
                disabled={!stdioEnabled && !(editing && editing.transport === 'stdio')}
                title={stdioEnabled ? '' : '当前部署未开启 stdio MCP'}
                onClick={() => setForm({ ...form, transport: 'stdio' })}
              >
                <Server size={14} /> stdio {!stdioEnabled && <span className="segment-note">未开启</span>}
              </button>
            </div>
          </div>
          {form.transport === 'http' ? (
            <>
              <label className="field">
                <span className="field-label">MCP 服务地址 *</span>
                <input
                  className="input mono"
                  value={form.url}
                  onChange={(e) => setForm({ ...form, url: e.target.value })}
                  placeholder="https://mcp.example.com/mcp 或 http://mock-mcp:8090/mcp"
                />
              </label>
              <div className="field">
                <div className="field-label-row">
                  <span className="field-label">请求头（Headers）</span>
                  <button
                    type="button"
                    className="link-btn"
                    onClick={() => setForm({ ...form, headers: [...form.headers, { key: '', value: '' }] })}
                  >
                    <Plus size={13} /> 添加请求头
                  </button>
                </div>
                <div className="kv-list">
                  {form.headers.map((row, idx) => (
                    <div key={idx} className="kv-row">
                      <input
                        className="input kv-key"
                        value={row.key}
                        onChange={(e) => setRow('headers', idx, { key: e.target.value, existing: false })}
                        placeholder="Header 名称，如 Authorization"
                        disabled={row.existing}
                      />
                      <input
                        className="input kv-value mono"
                        type="password"
                        value={row.value}
                        onChange={(e) => setRow('headers', idx, { value: e.target.value })}
                        placeholder={row.existing ? '已保存，留空保持不变' : '值，如 Bearer xxx'}
                        autoComplete="new-password"
                      />
                      <button type="button" className="icon-btn" onClick={() => setForm({ ...form, headers: form.headers.filter((_, i) => i !== idx) })} title="移除">
                        <X size={15} />
                      </button>
                    </div>
                  ))}
                </div>
                <span className="field-hint">编辑已有服务时，已保存的请求头名称不可修改；值留空表示保留原密钥。</span>
              </div>
            </>
          ) : (
            <>
              <div className="form-row-2">
                <label className="field">
                  <span className="field-label">启动命令 *</span>
                  <input className="input mono" value={form.command} onChange={(e) => setForm({ ...form, command: e.target.value })} placeholder="npx 或 /usr/local/bin/my-mcp" />
                </label>
                <label className="field">
                  <span className="field-label">超时时间（秒）</span>
                  <input className="input" type="number" min={1} max={120} value={form.timeout_sec} onChange={(e) => setForm({ ...form, timeout_sec: Number(e.target.value) })} />
                </label>
              </div>
              <label className="field">
                <span className="field-label">命令参数（每行一个）</span>
                <textarea className="input mono" rows={3} value={form.argsText} onChange={(e) => setForm({ ...form, argsText: e.target.value })} placeholder={'-y\n@modelcontextprotocol/server-everything'} />
              </label>
              <div className="field">
                <div className="field-label-row">
                  <span className="field-label">环境变量（Env）</span>
                  <button type="button" className="link-btn" onClick={() => setForm({ ...form, env: [...form.env, { key: '', value: '' }] })}>
                    <Plus size={13} /> 添加环境变量
                  </button>
                </div>
                <div className="kv-list">
                  {form.env.map((row, idx) => (
                    <div key={idx} className="kv-row">
                      <input
                        className="input kv-key"
                        value={row.key}
                        onChange={(e) => setRow('env', idx, { key: e.target.value, existing: false })}
                        placeholder="变量名，如 API_TOKEN"
                        disabled={row.existing}
                      />
                      <input
                        className="input kv-value mono"
                        type="password"
                        value={row.value}
                        onChange={(e) => setRow('env', idx, { value: e.target.value })}
                        placeholder={row.existing ? '已保存，留空保持不变' : '值'}
                        autoComplete="new-password"
                      />
                      <button type="button" className="icon-btn" onClick={() => setForm({ ...form, env: form.env.filter((_, i) => i !== idx) })} title="移除">
                        <X size={15} />
                      </button>
                    </div>
                  ))}
                </div>
                <span className="field-hint">stdio MCP 作为隔离沙箱内的子进程运行，仅继承此处配置的额外环境变量。</span>
              </div>
            </>
          )}
          {form.transport === 'http' && (
            <label className="field field-inline">
              <span className="field-label">超时时间（秒）</span>
              <input className="input input-narrow" type="number" min={1} max={120} value={form.timeout_sec} onChange={(e) => setForm({ ...form, timeout_sec: Number(e.target.value) })} />
            </label>
          )}
          <div className="form-switches">
            <div className="form-switch-row">
              <div>
                <div className="form-switch-title">启用该 MCP 服务</div>
                <div className="form-switch-desc">启用的服务默认加入新对话，可在会话配置中按需选择。</div>
              </div>
              <Switch checked={form.enabled} onChange={(v) => setForm({ ...form, enabled: v })} label="启用 MCP" />
            </div>
            <div className="form-switch-row">
              <div>
                <div className="form-switch-title">每次调用前需要确认</div>
                <div className="form-switch-desc">开启后 Agent 调用该服务的工具时会暂停并等待你在对话中批准。</div>
              </div>
              <Switch checked={form.require_confirmation} onChange={(v) => setForm({ ...form, require_confirmation: v })} label="调用前确认" />
            </div>
          </div>
        </div>
      </Modal>

      <Modal
        open={!!deleteTarget}
        onClose={() => !deleting && setDeleteTarget(null)}
        title="删除 MCP 服务"
        size="sm"
        footer={
          <>
            <button type="button" className="btn btn-ghost" onClick={() => setDeleteTarget(null)} disabled={deleting}>
              取消
            </button>
            <button type="button" className="btn btn-danger" onClick={confirmDelete} disabled={deleting}>
              {deleting ? '删除中…' : '删除'}
            </button>
          </>
        }
      >
        <p className="confirm-text">
          确定删除 MCP 服务「<strong>{deleteTarget?.name}</strong>」吗？其加密凭据会一并删除，选中该服务的对话会在下一条消息前自动移除它。
        </p>
      </Modal>
    </div>
  )
}
