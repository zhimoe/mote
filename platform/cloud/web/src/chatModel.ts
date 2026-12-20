import type { FileView, StoredMessage, ToolCall, ToolResult } from './types'
import { extractAttachmentNames, stripAttachmentBlock } from './utils'

export type ToolView = {
  id: string
  name: string
  args?: Record<string, unknown>
  output: string
  liveOutput?: string
  status: 'running' | 'done' | 'error'
  durationMs?: number
  exitCode?: number
}

export type ArtifactView = {
  key: string
  name: string
  path?: string
  fileId?: string
  size?: number
  contentType?: string
  workerArtifactId?: string
}

export type Block =
  | { type: 'text'; text: string }
  | { type: 'thinking'; text: string }
  | { type: 'tool'; tool: ToolView }

export type UserItem = {
  kind: 'user'
  key: string
  text: string
  attachments: string[]
  createdAt?: string
}

export type AssistantItem = {
  kind: 'assistant'
  key: string
  blocks: Block[]
  artifacts: ArtifactView[]
  error?: string
  stopReason?: string
  notice?: string
  usage?: Record<string, unknown>
  createdAt?: string
  live?: boolean
  pending?: boolean
}

export type ChatItem = UserItem | AssistantItem

export function parseArtifactOutput(content: string, files: FileView[]): ArtifactView | null {
  try {
    const parsed = JSON.parse(content)
    if (!parsed || typeof parsed !== 'object' || !parsed.id) return null
    const workerId = String(parsed.id)
    const file = files.find((f) => f.worker_artifact_id === workerId)
    return {
      key: workerId,
      name: String(parsed.name || file?.name || 'artifact'),
      path: typeof parsed.path === 'string' ? parsed.path : file?.worker_path,
      fileId: file?.id,
      size: typeof parsed.size === 'number' ? parsed.size : file?.size,
      contentType: file?.content_type,
      workerArtifactId: workerId,
    }
  } catch {
    return null
  }
}

function appendText(blocks: Block[], text: string) {
  if (!text) return
  const last = blocks[blocks.length - 1]
  if (last && last.type === 'text') {
    last.text += text
  } else {
    blocks.push({ type: 'text', text })
  }
}

function appendThinking(blocks: Block[], text: string) {
  if (!text) return
  const last = blocks[blocks.length - 1]
  if (last && last.type === 'thinking') {
    last.text += text
  } else {
    blocks.push({ type: 'thinking', text })
  }
}

export function buildChatItems(messages: StoredMessage[], files: FileView[]): ChatItem[] {
  const items: ChatItem[] = []
  let current: AssistantItem | null = null

  const ensureAssistant = (createdAt?: string): AssistantItem => {
    if (!current) {
      current = { kind: 'assistant', key: `a-${items.length}`, blocks: [], artifacts: [], createdAt }
      items.push(current)
    }
    return current
  }

  const addArtifact = (group: AssistantItem, artifact: ArtifactView | null) => {
    if (!artifact) return
    if (group.artifacts.some((a) => a.workerArtifactId === artifact.workerArtifactId || a.key === artifact.key)) return
    group.artifacts.push(artifact)
  }

  for (const msg of messages) {
    if (msg.role === 'system' || msg.kind === 'compaction') continue
    if (msg.role === 'user') {
      const raw = msg.content || ''
      const text = stripAttachmentBlock(raw)
      if (!text && !extractAttachmentNames(raw).length) continue
      current = null
      items.push({
        kind: 'user',
        key: msg.id,
        text,
        attachments: extractAttachmentNames(raw),
        createdAt: msg.created_at,
      })
      continue
    }
    if (msg.role === 'assistant') {
      const group = ensureAssistant(msg.created_at)
      if (msg.thinking) appendThinking(group.blocks, msg.thinking)
      const calls: ToolCall[] = msg.tool_calls || []
      for (const call of calls) {
        group.blocks.push({
          type: 'tool',
          tool: { id: call.id, name: call.name, args: call.arguments, output: '', status: 'running' },
        })
      }
      if (msg.content) appendText(group.blocks, msg.content)
      continue
    }
    if (msg.role === 'tool') {
      const group = ensureAssistant(msg.created_at)
      const res: ToolResult | undefined = msg.tool_result
      if (!res) continue
      let toolBlock = group.blocks.find((b): b is Extract<Block, { type: 'tool' }> => b.type === 'tool' && b.tool.id === res.tool_call_id)
      if (!toolBlock) {
        const synthetic: ToolView = { id: res.tool_call_id || `tool-${group.blocks.length}`, name: res.name, output: '', status: 'running' }
        group.blocks.push({ type: 'tool', tool: synthetic })
        toolBlock = group.blocks[group.blocks.length - 1] as Extract<Block, { type: 'tool' }>
      }
      toolBlock.tool.output = res.content || ''
      toolBlock.tool.status = res.is_error ? 'error' : 'done'
      toolBlock.tool.durationMs = res.duration_ms
      toolBlock.tool.exitCode = res.exit_code
      if (res.name === 'publish_artifact' && !res.is_error) {
        addArtifact(group, parseArtifactOutput(res.content || '', files))
      }
    }
  }
  return items
}
