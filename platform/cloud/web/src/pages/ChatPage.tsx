import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent } from 'react'
import { useNavigate, useParams } from 'react-router-dom'
import {
  AlertTriangle,
  BarChart3,
  Check,
  FileText,
  FolderOpen,
  Loader2,
  Menu,
  Pencil,
  RefreshCw,
  SlidersHorizontal,
  Sparkles,
  Table2,
  WandSparkles,
  X,
} from 'lucide-react'
import { api, mcpApi, sessionsApi, skillsApi, uploadSessionFile } from '../api'
import type { FileView, MoteEvent, SessionDetail, SessionView, StoredMessage } from '../types'
import { MOTE_EVENT_TYPES } from '../types'
import { buildChatItems, parseArtifactOutput, type ArtifactView, type Block, type ToolView } from '../chatModel'
import { AssistantTurn, UserBubble } from '../components/ChatItems'
import { Composer, type Attachment } from '../components/Composer'
import { ApprovalCards, AskCards } from '../components/InteractionCards'
import { FilesPanel } from '../components/FilesPanel'
import { PreviewModal } from '../components/PreviewModal'
import { SessionConfigModal } from '../components/SessionConfigModal'
import { BrandMark } from '../components/Brand'
import { useAuth } from '../context/AuthContext'
import { useToast } from '../context/ToastContext'
import { useWorkspace } from '../context/WorkspaceContext'
import { cx, formatBytes } from '../utils'

type PendingDraft = {
  sessionId: string
  text: string
  files: File[]
  autoSend: boolean
}
let pendingDraft: PendingDraft | null = null
function takePendingDraft(sessionId: string): PendingDraft | null {
  if (pendingDraft && pendingDraft.sessionId === sessionId) {
    const draft = pendingDraft
    pendingDraft = null
    return draft
  }
  return null
}

type LiveState = {
  turnId: string
  blocks: Block[]
  artifacts: ArtifactView[]
  error?: string
  notice?: string
  stopReason?: string
  pending: boolean
  startedAt: number
}

type OptimisticUser = {
  text: string
  files: FileView[]
}

const SUGGESTIONS = [
  { icon: Table2, title: '分析表格数据', desc: '上传 CSV，自动统计并生成图表与报告', prompt: '请分析我上传的 CSV 数据，生成分析报告、汇总表和图表。' },
  { icon: FileText, title: '总结文档要点', desc: '提炼上传资料的核心结论与行动项', prompt: '请阅读我上传的文件，提炼核心要点并整理成结构化摘要。' },
  { icon: BarChart3, title: '生成可视化图表', desc: '把数据变成清晰的图表与指标', prompt: '请根据上传的数据生成可视化图表，并解释主要趋势。' },
  { icon: WandSparkles, title: '调用技能与 MCP', desc: '组合个人技能和外部工具完成任务', prompt: '请使用我配置的技能和 MCP 工具帮我完成一个任务。' },
]

export function ChatRoute() {
  const { sessionId } = useParams()
  return <ChatPage key={sessionId || 'new'} sessionId={sessionId} />
}

export default function ChatPage({ sessionId }: { sessionId?: string }) {
  const navigate = useNavigate()
  const { capabilities, refreshMe } = useAuth()
  const { upsertSession, setSidebarOpen } = useWorkspace()
  const { toast } = useToast()

  const [detail, setDetail] = useState<SessionDetail | null>(null)
  const [loading, setLoading] = useState(!!sessionId)
  const [loadError, setLoadError] = useState('')
  const [live, setLive] = useState<LiveState | null>(null)
  const [pendingUser, setPendingUser] = useState<OptimisticUser | null>(null)
  const [pendingApprovals, setPendingApprovals] = useState<Record<string, unknown>[]>([])
  const [pendingAsks, setPendingAsks] = useState<Record<string, unknown>[]>([])
  const [input, setInput] = useState('')
  const [attachments, setAttachments] = useState<Attachment[]>([])
  const [sending, setSending] = useState(false)
  const [streaming, setStreaming] = useState(false)
  const [sseStatus, setSseStatus] = useState<'idle' | 'connecting' | 'open' | 'reconnecting'>('idle')
  const [previewFileId, setPreviewFileId] = useState<string | null>(null)
  const [panelOpen, setPanelOpen] = useState(false)
  const [configOpen, setConfigOpen] = useState(false)
  const [editingTitle, setEditingTitle] = useState(false)
  const [titleDraft, setTitleDraft] = useState('')
  const [dragging, setDragging] = useState(false)
  const [creating, setCreating] = useState(false)
  const [newDefaults, setNewDefaults] = useState({ skills: 0, mcp: 0 })

  const esRef = useRef<EventSource | null>(null)
  const lastSeqRef = useRef(0)
  const liveRef = useRef<LiveState | null>(null)
  const pendingUserRef = useRef<OptimisticUser | null>(null)
  const streamingRef = useRef(false)
  const sendingRef = useRef(false)
  const sessionIdRef = useRef<string | undefined>(sessionId)
  const filesRef = useRef<FileView[]>([])
  const scrollRef = useRef<HTMLDivElement>(null)
  const stickRef = useRef(true)
  const dragDepth = useRef(0)
  const handleEventRef = useRef<(ev: MoteEvent) => void>(() => {})
  const sendPromptRef = useRef<(sid: string, content: string, files: FileView[]) => Promise<void>>(async () => {})
  const reloadRef = useRef<() => void>(() => {})

  sessionIdRef.current = sessionId
  filesRef.current = detail?.files || []

  const setLiveBoth = useCallback((updater: (prev: LiveState | null) => LiveState | null) => {
    setLive((prev) => {
      const next = updater(prev)
      liveRef.current = next
      return next
    })
  }, [])

  const setPendingUserBoth = useCallback((value: OptimisticUser | null) => {
    pendingUserRef.current = value
    setPendingUser(value)
  }, [])

  const setStreamingBoth = useCallback((value: boolean) => {
    streamingRef.current = value
    setStreaming(value)
  }, [])

  const setSendingBoth = useCallback((value: boolean) => {
    sendingRef.current = value
    setSending(value)
  }, [])

  const setApprovalsBoth = useCallback((updater: (prev: Record<string, unknown>[]) => Record<string, unknown>[]) => {
    setPendingApprovals(updater)
  }, [])

  const setAsksBoth = useCallback((updater: (prev: Record<string, unknown>[]) => Record<string, unknown>[]) => {
    setPendingAsks(updater)
  }, [])

  const finishReload = useCallback(
    async (sid: string) => {
      try {
        const data = await sessionsApi.get(sid)
        if (sessionIdRef.current !== sid) return
        setDetail(data)
        upsertSession(data.session)
        setApprovalsBoth(() => data.state.pending_approvals || [])
        setAsksBoth(() => data.state.pending_asks || [])
        if (data.state.online) lastSeqRef.current = Math.max(lastSeqRef.current, data.state.last_seq)
        setPendingUserBoth(null)
        if (data.state.busy) {
          setLiveBoth(() => ({
            turnId: data.state.active_turn_id || '',
            blocks: data.state.draft ? [{ type: 'text', text: data.state.draft }] : [],
            artifacts: [],
            pending: true,
            startedAt: Date.now(),
          }))
          setStreamingBoth(true)
        } else {
          setLiveBoth(() => null)
          setStreamingBoth(false)
        }
      } catch {
        setLiveBoth((prev) => (prev ? { ...prev, pending: false } : prev))
        setStreamingBoth(false)
      } finally {
        setSendingBoth(false)
      }
    },
    [setApprovalsBoth, setAsksBoth, setLiveBoth, setPendingUserBoth, setSendingBoth, setStreamingBoth, upsertSession],
  )

  reloadRef.current = () => {
    if (sessionIdRef.current) finishReload(sessionIdRef.current)
  }

  const connectSSE = useCallback(
    (cursor: number) => {
      const sid = sessionIdRef.current
      if (!sid) return
      if (esRef.current) {
        esRef.current.close()
        esRef.current = null
      }
      setSseStatus('connecting')
      const es = new EventSource(`/api/sessions/${sid}/events?last_seq=${Math.max(0, cursor)}`)
      esRef.current = es
      es.onopen = () => {
        if (esRef.current === es) setSseStatus('open')
      }
      es.onerror = () => {
        if (esRef.current === es) setSseStatus('reconnecting')
      }
      for (const type of MOTE_EVENT_TYPES) {
        es.addEventListener(type, (e) => {
          if (esRef.current !== es) return
          const raw = (e as MessageEvent).data
          if (!raw) return
          let ev: MoteEvent
          try {
            ev = JSON.parse(raw)
          } catch {
            return
          }
          if (!ev.type) ev.type = type
          if (ev.type === 'resync_required') {
            es.close()
            if (esRef.current === es) esRef.current = null
            reloadRef.current()
            sessionsApi
              .get(sid)
              .then((data) => {
                if (sessionIdRef.current !== sid) return
                lastSeqRef.current = data.state.last_seq
                if (data.state.online) connectSSE(data.state.last_seq)
              })
              .catch(() => {})
            return
          }
          if (typeof ev.seq === 'number') {
            if (ev.seq <= lastSeqRef.current) return
            lastSeqRef.current = ev.seq
          }
          handleEventRef.current(ev)
        })
      }
    },
    [],
  )

  // Event reducer: always read through refs so a single EventSource closure sees fresh handlers.
  handleEventRef.current = (ev: MoteEvent) => {
    const type = ev.type
    const payload = (ev.payload || {}) as Record<string, unknown>
    const ensureLive = (resetForTurn: boolean): LiveState => {
      const current = liveRef.current
      const turnChanged = !!(current && ev.turn_id && current.turnId && current.turnId !== ev.turn_id)
      if (!current || resetForTurn || turnChanged) {
        const fresh: LiveState = { turnId: ev.turn_id || '', blocks: [], artifacts: [], pending: true, startedAt: Date.now() }
        setLiveBoth(() => fresh)
        setStreamingBoth(true)
        return fresh
      }
      if (ev.turn_id && !current.turnId) {
        const updated = { ...current, turnId: ev.turn_id }
        setLiveBoth(() => updated)
        return updated
      }
      if (!current.pending) {
        const updated = { ...current, pending: true }
        setLiveBoth(() => updated)
        return updated
      }
      return current
    }

    const updateLive = (fn: (prev: LiveState) => LiveState) => {
      setLiveBoth((prev) => (prev ? fn(prev) : prev))
    }

    switch (type) {
      case 'turn_start': {
        ensureLive(true)
        setStreamingBoth(true)
        break
      }
      case 'text_delta':
      case 'thinking_delta': {
        const text = typeof payload.text === 'string' ? payload.text : ''
        if (!text) break
        ensureLive(false)
        const blockType = type === 'text_delta' ? 'text' : 'thinking'
        updateLive((prev) => {
          const blocks = [...prev.blocks]
          const last = blocks[blocks.length - 1]
          if (last && last.type === blockType) {
            blocks[blocks.length - 1] = { ...last, text: last.text + text } as Block
          } else {
            blocks.push(blockType === 'text' ? { type: 'text', text } : { type: 'thinking', text })
          }
          return { ...prev, blocks, pending: true }
        })
        break
      }
      case 'tool_call_start': {
        const callId = String(payload.call_id || `tool-${Date.now()}`)
        const name = String(payload.tool_name || '')
        const args = (payload.args && typeof payload.args === 'object' ? payload.args : undefined) as Record<string, unknown> | undefined
        ensureLive(false)
        updateLive((prev) => {
          if (prev.blocks.some((b) => b.type === 'tool' && b.tool.id === callId)) return prev
          const blocks = [...prev.blocks]
          blocks.push({ type: 'tool', tool: { id: callId, name, args, output: '', status: 'running' } })
          return { ...prev, blocks, pending: true }
        })
        break
      }
      case 'tool_output_delta': {
        const callId = String(payload.call_id || '')
        const text = typeof payload.text === 'string' ? payload.text : ''
        if (!callId || !text) break
        updateLive((prev) => ({
          ...prev,
          blocks: prev.blocks.map((b) =>
            b.type === 'tool' && b.tool.id === callId
              ? { ...b, tool: { ...b.tool, liveOutput: ((b.tool.liveOutput || '') + text).slice(-24000) } }
              : b,
          ),
        }))
        break
      }
      case 'tool_call_result': {
        const callId = String(payload.call_id || '')
        const name = String(payload.tool_name || '')
        const content = typeof payload.content === 'string' ? payload.content : ''
        const isError = payload.is_error === true
        const duration = typeof payload.duration_ms === 'number' ? payload.duration_ms : undefined
        const exitCode = typeof payload.exit_code === 'number' ? payload.exit_code : undefined
        let artifact: ArtifactView | null = null
        if (name === 'publish_artifact' && !isError) artifact = parseArtifactOutput(content, filesRef.current)
        ensureLive(false)
        updateLive((prev) => {
          let found = false
          const blocks = prev.blocks.map((b) => {
            if (b.type !== 'tool' || b.tool.id !== callId) return b
            found = true
            const tool: ToolView = { ...b.tool, name: b.tool.name || name, output: content, status: isError ? 'error' : 'done', durationMs: duration, exitCode }
            return { ...b, tool }
          })
          if (!found) {
            blocks.push({
              type: 'tool',
              tool: { id: callId || `tool-${Date.now()}`, name, output: content, status: isError ? 'error' : 'done', durationMs: duration, exitCode },
            })
          }
          const artifacts = [...prev.artifacts]
          if (artifact && !artifacts.some((a) => a.workerArtifactId === artifact!.workerArtifactId)) artifacts.push(artifact)
          return { ...prev, blocks, artifacts }
        })
        break
      }
      case 'approval_required': {
        const id = String(payload.approval_id || '')
        if (!id) break
        setApprovalsBoth((prev) => (prev.some((p) => p.approval_id === id) ? prev : [...prev, payload]))
        break
      }
      case 'approval_resolved': {
        const id = String(payload.approval_id || '')
        setApprovalsBoth((prev) => prev.filter((p) => p.approval_id !== id))
        break
      }
      case 'ask_required': {
        const id = String(payload.ask_id || '')
        if (!id) break
        setAsksBoth((prev) => (prev.some((p) => p.ask_id === id) ? prev : [...prev, payload]))
        break
      }
      case 'ask_resolved': {
        const id = String(payload.ask_id || '')
        setAsksBoth((prev) => prev.filter((p) => p.ask_id !== id))
        break
      }
      case 'error': {
        const message = typeof payload.error === 'string' ? payload.error : '执行过程中出现错误'
        updateLive((prev) => ({ ...prev, error: message }))
        break
      }
      case 'notice': {
        const message = typeof payload.message === 'string' ? payload.message : ''
        if (message) updateLive((prev) => ({ ...prev, notice: message }))
        break
      }
      case 'done': {
        const stopReason = typeof payload.stop_reason === 'string' ? payload.stop_reason : ''
        const doneError = typeof payload.error === 'string' ? payload.error : undefined
        setLiveBoth((prev) => (prev ? { ...prev, pending: false, stopReason, error: prev.error || doneError } : prev))
        setStreamingBoth(false)
        setApprovalsBoth(() => [])
        setAsksBoth(() => [])
        if (sessionIdRef.current) finishReload(sessionIdRef.current)
        refreshMe()
        break
      }
      default:
        break
    }
  }

  const uploadFiles = useCallback(
    async (sid: string, files: File[]): Promise<FileView[]> => {
      const uploaded: FileView[] = []
      const tasks = files.map(async (file, idx) => {
        const key = `local-${Date.now()}-${idx}-${file.name}`
        if (capabilities && file.size > capabilities.limits.max_upload_bytes) {
          setAttachments((prev) => [
            ...prev,
            { key, name: file.name, size: file.size, contentType: file.type, status: 'error', progress: 0, error: `超过 ${formatBytes(capabilities.limits.max_upload_bytes)} 限制` },
          ])
          return
        }
        setAttachments((prev) => [...prev, { key, name: file.name, size: file.size, contentType: file.type, status: 'uploading', progress: 0 }])
        try {
          const view = await uploadSessionFile(sid, file, (percent) => {
            setAttachments((prev) => prev.map((a) => (a.key === key ? { ...a, progress: percent } : a)))
          })
          setAttachments((prev) => prev.map((a) => (a.key === key ? { ...a, status: 'done', progress: 100, fileId: view.id } : a)))
          uploaded.push(view)
          if (sessionIdRef.current === sid) {
            setDetail((prev) => (prev ? { ...prev, files: [...prev.files.filter((f) => f.id !== view.id), view] } : prev))
          }
        } catch (err) {
          const message = err instanceof Error ? err.message : '上传失败'
          setAttachments((prev) => prev.map((a) => (a.key === key ? { ...a, status: 'error', error: message } : a)))
          toast(`${file.name}：${message}`, 'error')
        }
      })
      await Promise.all(tasks)
      return uploaded
    },
    [capabilities, toast],
  )

  const sendPrompt = useCallback(
    async (sid: string, content: string, files: FileView[]) => {
      if (sendingRef.current || streamingRef.current) return
      setSendingBoth(true)
      stickRef.current = true
      setPendingUserBoth({ text: content, files })
      setLiveBoth(() => ({ turnId: '', blocks: [], artifacts: [], pending: true, startedAt: Date.now() }))
      setStreamingBoth(true)
      setInput('')
      setAttachments([])
      try {
        const resp = await sessionsApi.prompt(sid, content, files.map((f) => f.id))
        if (sessionIdRef.current !== sid) return
        upsertSession(resp.session)
        setDetail((prev) => (prev ? { ...prev, session: resp.session } : prev))
        const es = esRef.current
        if (es && es.readyState === EventSource.OPEN) {
          setLiveBoth((prev) => (prev ? { ...prev, turnId: prev.turnId || resp.turn_id } : prev))
        } else {
          lastSeqRef.current = resp.cursor
          connectSSE(resp.cursor)
        }
      } catch (err) {
        if (sessionIdRef.current !== sid) return
        setPendingUserBoth(null)
        setLiveBoth(() => null)
        setStreamingBoth(false)
        setInput((prev) => prev || content)
        if (files.length) {
          setAttachments(
            files.map((f) => ({
              key: `restore-${f.id}`,
              name: f.name,
              size: f.size,
              contentType: f.content_type,
              status: 'done' as const,
              progress: 100,
              fileId: f.id,
            })),
          )
        }
        toast(err instanceof Error ? err.message : '发送失败', 'error')
      } finally {
        setSendingBoth(false)
      }
    },
    [connectSSE, setLiveBoth, setPendingUserBoth, setSendingBoth, setStreamingBoth, toast, upsertSession],
  )
  sendPromptRef.current = sendPrompt

  // Load conversation on mount / session switch.
  useEffect(() => {
    let cancelled = false
    esRef.current?.close()
    esRef.current = null
    lastSeqRef.current = 0
    liveRef.current = null
    setLive(null)
    setPendingUserBoth(null)
    setApprovalsBoth(() => [])
    setAsksBoth(() => [])
    setDetail(null)
    setLoadError('')
    setLoading(!!sessionId)
    setStreamingBoth(false)
    setSendingBoth(false)
    setInput('')
    setAttachments([])
    setPreviewFileId(null)
    setPanelOpen(false)
    setConfigOpen(false)
    setSseStatus('idle')
    setEditingTitle(false)
    stickRef.current = true

    if (!sessionId) return

    ;(async () => {
      try {
        const data = await sessionsApi.get(sessionId)
        if (cancelled) return
        setDetail(data)
        upsertSession(data.session)
        setApprovalsBoth(() => data.state.pending_approvals || [])
        setAsksBoth(() => data.state.pending_asks || [])
        setLoading(false)
        if (data.state.online) {
          lastSeqRef.current = data.state.last_seq
          connectSSE(data.state.last_seq)
        }
        if (data.state.busy) {
          setLiveBoth(() => ({
            turnId: data.state.active_turn_id || '',
            blocks: data.state.draft ? [{ type: 'text', text: data.state.draft }] : [],
            artifacts: [],
            pending: true,
            startedAt: Date.now(),
          }))
          setStreamingBoth(true)
        }
        const draft = takePendingDraft(sessionId)
        if (draft) {
          let uploaded: FileView[] = []
          if (draft.files.length) uploaded = await uploadFiles(sessionId, draft.files)
          if (draft.autoSend && draft.text.trim()) {
            await sendPromptRef.current(sessionId, draft.text.trim(), uploaded)
          } else if (draft.text) {
            setInput(draft.text)
          }
        }
      } catch (err) {
        if (!cancelled) {
          setLoading(false)
          setLoadError(err instanceof Error ? err.message : '加载对话失败')
        }
      }
    })()

    return () => {
      cancelled = true
      if (esRef.current) {
        esRef.current.close()
        esRef.current = null
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId])

  useEffect(() => {
    if (sessionId) return
    let cancelled = false
    Promise.all([skillsApi.list(), mcpApi.list()])
      .then(([skillResp, mcpResp]) => {
        if (cancelled) return
        setNewDefaults({
          skills: (skillResp.builtin?.length || 0) + (skillResp.skills || []).filter((s) => s.enabled).length,
          mcp: (mcpResp.servers || []).filter((m) => m.enabled && (m.transport !== 'stdio' || mcpResp.stdio_enabled)).length,
        })
      })
      .catch(() => {})
    return () => {
      cancelled = true
    }
  }, [sessionId])

  // Auto scroll while streaming when the user is near the bottom.
  useEffect(() => {
    if (!stickRef.current) return
    const el = scrollRef.current
    if (el) el.scrollTop = el.scrollHeight
  }, [detail?.messages, live, pendingUser, pendingApprovals, pendingAsks])

  const items = useMemo(() => (detail ? buildChatItems(detail.messages, detail.files) : []), [detail])

  const handleScroll = () => {
    const el = scrollRef.current
    if (!el) return
    stickRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 140
  }

  const ensureSession = async (): Promise<SessionView | null> => {
    if (creating) return null
    setCreating(true)
    try {
      const created = await sessionsApi.create()
      upsertSession(created)
      return created
    } catch (err) {
      toast(err instanceof Error ? err.message : '创建对话失败', 'error')
      return null
    } finally {
      setCreating(false)
    }
  }

  const handleFilesReceived = async (files: File[]) => {
    if (!files.length) return
    if (!sessionId) {
      const created = await ensureSession()
      if (!created) return
      pendingDraft = { sessionId: created.id, text: input, files, autoSend: false }
      navigate(`/c/${created.id}`)
      return
    }
    await uploadFiles(sessionId, files)
  }

  const handleSend = async () => {
    const text = input.trim()
    const ready = attachments.filter((a) => a.status === 'done' && a.fileId)
    if (!text && ready.length === 0) return
    if (attachments.some((a) => a.status === 'uploading')) return
    const content = text || '请阅读我上传的文件并进行分析。'
    const fileViews: FileView[] = ready.map((a) => ({
      id: a.fileId!,
      name: a.name,
      kind: 'input',
      content_type: a.contentType || 'application/octet-stream',
      size: a.size,
      sha256: '',
      status: 'uploaded',
      created_at: new Date().toISOString(),
    }))
    if (!sessionId) {
      const created = await ensureSession()
      if (!created) return
      pendingDraft = { sessionId: created.id, text: content, files: [], autoSend: true }
      setInput('')
      setAttachments([])
      navigate(`/c/${created.id}`)
      return
    }
    await sendPrompt(sessionId, content, fileViews)
  }

  const handleStop = async () => {
    if (!sessionId) return
    try {
      await sessionsApi.cancel(sessionId)
    } catch (err) {
      toast(err instanceof Error ? err.message : '停止失败', 'error')
    }
  }

  const removeAttachment = (key: string) => {
    const target = attachments.find((a) => a.key === key)
    setAttachments((prev) => prev.filter((a) => a.key !== key))
    if (target?.fileId && sessionId) {
      sessionsApi
        .deleteFile(sessionId, target.fileId)
        .then(() => setDetail((prev) => (prev ? { ...prev, files: prev.files.filter((f) => f.id !== target.fileId) } : prev)))
        .catch(() => {})
    }
  }

  const decideApproval = async (id: string, approved: boolean) => {
    if (!sessionId) return
    try {
      await api(`/api/sessions/${sessionId}/approvals/${id}`, { body: { approved, always_allow: false } })
      setApprovalsBoth((prev) => prev.filter((p) => p.approval_id !== id))
    } catch (err) {
      toast(err instanceof Error ? err.message : '提交审批失败', 'error')
    }
  }

  const submitAsk = async (id: string, payload: Record<string, unknown>) => {
    if (!sessionId) return
    try {
      await api(`/api/sessions/${sessionId}/asks/${id}`, { body: payload })
      setAsksBoth((prev) => prev.filter((p) => p.ask_id !== id))
    } catch (err) {
      toast(err instanceof Error ? err.message : '提交回答失败', 'error')
      throw err
    }
  }

  const saveTitle = async () => {
    if (!sessionId || !detail) {
      setEditingTitle(false)
      return
    }
    const next = titleDraft.trim()
    setEditingTitle(false)
    if (!next || next === detail.session.title) return
    try {
      const updated = await sessionsApi.patch(sessionId, { title: next })
      setDetail((prev) => (prev ? { ...prev, session: updated } : prev))
      upsertSession(updated)
    } catch (err) {
      toast(err instanceof Error ? err.message : '重命名失败', 'error')
    }
  }

  const onDragEnter = (ev: DragEvent) => {
    if (!ev.dataTransfer.types.includes('Files')) return
    ev.preventDefault()
    dragDepth.current += 1
    setDragging(true)
  }
  const onDragOver = (ev: DragEvent) => {
    if (dragging) {
      ev.preventDefault()
      ev.dataTransfer.dropEffect = 'copy'
    }
  }
  const onDragLeave = (ev: DragEvent) => {
    if (!dragging) return
    ev.preventDefault()
    dragDepth.current = Math.max(0, dragDepth.current - 1)
    if (dragDepth.current === 0) setDragging(false)
  }
  const onDrop = (ev: DragEvent) => {
    ev.preventDefault()
    dragDepth.current = 0
    setDragging(false)
    const files = Array.from(ev.dataTransfer.files || [])
    if (files.length) handleFilesReceived(files)
  }

  const previewFile = previewFileId ? detail?.files.find((f) => f.id === previewFileId) || null : null
  const outputCount = detail?.files.filter((f) => f.kind === 'output').length || 0
  const inputCount = detail?.files.filter((f) => f.kind === 'input').length || 0
  const connectionLabel = streaming
    ? '正在执行'
    : detail?.state.online
      ? sseStatus === 'open'
        ? '沙箱在线'
        : '连接中'
      : '沙箱待启动'
  const isNew = !sessionId
  const showWelcome = isNew || (!!detail && items.length === 0 && !live && !pendingUser)
  const configChanged = !!detail && detail.session.selected_skill_ids.length + detail.session.selected_mcp_ids.length > 0
  const runtimeSkillCount = detail?.runtime.skills.length ?? newDefaults.skills
  const runtimeMcpCount = detail?.runtime.mcp.length ?? newDefaults.mcp
  const canRenderComposer = !loading && !loadError && (!!detail || isNew)
  const openConfig = () => {
    if (!detail) {
      toast('发送第一条消息后，可在「会话配置」中按需调整技能与 MCP', 'info')
      return
    }
    setConfigOpen(true)
  }

  return (
    <div className="chat-page" onDragEnter={onDragEnter} onDragOver={onDragOver} onDragLeave={onDragLeave} onDrop={onDrop}>
      <header className="chat-header">
        <div className="chat-header-left">
          <button type="button" className="icon-btn mobile-menu-btn" onClick={() => setSidebarOpen(true)} aria-label="打开侧栏">
            <Menu size={19} />
          </button>
          {detail ? (
            editingTitle ? (
              <input
                className="title-input"
                autoFocus
                value={titleDraft}
                onChange={(e) => setTitleDraft(e.target.value)}
                onBlur={saveTitle}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && !e.nativeEvent.isComposing) saveTitle()
                  if (e.key === 'Escape') setEditingTitle(false)
                }}
                maxLength={120}
              />
            ) : (
              <button
                type="button"
                className="chat-title-btn"
                onClick={() => {
                  setTitleDraft(detail.session.title)
                  setEditingTitle(true)
                }}
                title="点击重命名"
              >
                <span className="chat-title">{detail.session.title || '新对话'}</span>
                <Pencil size={13} className="chat-title-pencil" />
              </button>
            )
          ) : (
            <span className={cx('chat-title', sessionId && 'muted')}>{sessionId ? '加载中…' : '新对话'}</span>
          )}
          {detail && (
            <span className={cx('status-pill', streaming && 'is-busy', detail.state.online && sseStatus === 'open' && 'is-online')}>
              <span className="status-dot" />
              {connectionLabel}
            </span>
          )}
        </div>
        <div className="chat-header-right">
          {detail && (
            <>
              <span className="model-badge" title="当前模型">
                <Sparkles size={13} />
                {detail.session.model || capabilities?.model || 'Mote'}
              </span>
              <button type="button" className="header-btn" onClick={() => openConfig()}>
                <SlidersHorizontal size={15} />
                <span className="header-btn-label">会话配置</span>
                {configChanged && <span className="header-count">{runtimeSkillCount + runtimeMcpCount}</span>}
              </button>
              <button type="button" className="header-btn" onClick={() => setPanelOpen(true)}>
                <FolderOpen size={15} />
                <span className="header-btn-label">产物</span>
                {outputCount > 0 && <span className="header-count">{outputCount}</span>}
              </button>
            </>
          )}
        </div>
      </header>

      <div className="chat-scroll" ref={scrollRef} onScroll={handleScroll}>
        <div className={cx('chat-inner', showWelcome && 'chat-inner-welcome')}>
          {loading && (
            <div className="chat-loading">
              <Loader2 size={22} className="spin" />
              <span>正在连接对话…</span>
            </div>
          )}
          {!loading && loadError && (
            <div className="chat-load-error">
              <AlertTriangle size={24} />
              <h3>无法打开该对话</h3>
              <p>{loadError}</p>
              <button type="button" className="btn btn-primary" onClick={() => window.location.reload()}>
                <RefreshCw size={15} /> 重新加载
              </button>
            </div>
          )}
          {!loading && !loadError && showWelcome && (
            <div className="welcome">
              <div className="welcome-mark">
                <BrandMark size={54} />
              </div>
              <div className="welcome-eyebrow">MOTE CLOUD · 云端智能体工作台</div>
              <h1 className="welcome-title">今天想完成什么？</h1>
              <p className="welcome-sub">
                上传文件、分析数据、生成可下载的产物，或者连接 MCP 与个人技能。
                <br />
                每个对话都拥有独立隔离的 Agent 沙箱，随时可以继续追问。
              </p>
              <div className="welcome-runtime">
                <span className="runtime-chip">
                  <Sparkles size={13} /> {detail?.session.model || capabilities?.model || 'Mote'}
                </span>
                <button type="button" className="runtime-chip runtime-chip-btn" onClick={openConfig}>
                  <SlidersHorizontal size={13} /> 技能 {runtimeSkillCount} · MCP {runtimeMcpCount}
                </button>
                {detail?.runtime.mcp.map((m) => (
                  <span key={m.slug} className={cx('runtime-chip', m.connected ? 'runtime-ok' : 'runtime-muted')} title={m.error || m.status}>
                    <span className="status-dot" /> {m.name}
                  </span>
                ))}
              </div>
              <div className="suggestion-grid">
                {SUGGESTIONS.map((s, idx) => {
                  const Icon = s.icon
                  return (
                    <button
                      key={s.title}
                      type="button"
                      className={cx('suggestion-card', `suggestion-${idx}`)}
                      onClick={() => {
                        setInput(s.prompt)
                        window.setTimeout(() => document.querySelector<HTMLTextAreaElement>('.composer-input')?.focus(), 30)
                      }}
                    >
                      <span className="suggestion-icon">
                        <Icon size={19} />
                      </span>
                      <span className="suggestion-title">{s.title}</span>
                      <span className="suggestion-desc">{s.desc}</span>
                    </button>
                  )
                })}
              </div>
            </div>
          )}
          {!loading && !loadError && !showWelcome && detail && (
            <div className="messages">
              {items.map((item) =>
                item.kind === 'user' ? (
                  <UserBubble key={item.key} item={item} />
                ) : (
                  <AssistantTurn key={item.key} item={item} sid={detail.session.id} onPreview={setPreviewFileId} />
                ),
              )}
              {pendingUser && (
                <UserBubble
                  key="pending-user"
                  item={{
                    kind: 'user',
                    key: 'pending-user',
                    text: pendingUser.text,
                    attachments: pendingUser.files.map((f) => f.name),
                  }}
                />
              )}
              {live && (
                <AssistantTurn
                  key="live-turn"
                  item={{
                    kind: 'assistant',
                    key: 'live-turn',
                    blocks: live.blocks,
                    artifacts: live.artifacts,
                    error: live.error,
                    notice: live.notice,
                    stopReason: live.stopReason,
                    pending: live.pending,
                  }}
                  sid={detail.session.id}
                  onPreview={setPreviewFileId}
                />
              )}
            </div>
          )}
        </div>
      </div>

      {canRenderComposer && (
        <div className="composer-shell">
          <div className="composer-inner">
            <ApprovalCards approvals={pendingApprovals} onDecision={decideApproval} />
            <AskCards asks={pendingAsks} onSubmit={submitAsk} />
            <Composer
              value={input}
              onChange={setInput}
              onSend={handleSend}
              onStop={handleStop}
              onFiles={handleFilesReceived}
              attachments={attachments}
              onRemoveAttachment={removeAttachment}
              streaming={streaming}
              sending={sending || creating}
              skillCount={runtimeSkillCount}
              mcpCount={runtimeMcpCount}
              onOpenConfig={openConfig}
              dragging={dragging}
              maxUploadBytes={capabilities?.limits.max_upload_bytes}
            />
          </div>
        </div>
      )}

      {detail && (
        <>
          <FilesPanel
            open={panelOpen}
            onClose={() => setPanelOpen(false)}
            files={detail.files}
            sid={detail.session.id}
            onPreview={(fid) => setPreviewFileId(fid)}
          />
          <PreviewModal sid={detail.session.id} file={previewFile} open={!!previewFileId && !!previewFile} onClose={() => setPreviewFileId(null)} />
          <SessionConfigModal
            open={configOpen}
            onClose={() => setConfigOpen(false)}
            detail={detail}
            onSaved={(updated, message) => {
              setDetail((prev) => (prev ? { ...prev, session: updated } : prev))
              upsertSession(updated)
              toast(message, 'success')
            }}
          />
        </>
      )}
    </div>
  )
}

// Re-export small helpers used only for type checking in some bundlers.
export const __chatPageHelpers = { cx, inputCountPlaceholder: 0 }
