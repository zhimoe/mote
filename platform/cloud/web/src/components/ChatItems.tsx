import { useEffect, useMemo, useRef, useState } from 'react'
import {
  BookOpen,
  Check,
  CheckCircle2,
  ChevronDown,
  Copy,
  Download,
  Eye,
  FileText,
  Globe,
  Loader2,
  PackageCheck,
  Plug,
  SquareTerminal,
  Wrench,
  XCircle,
} from 'lucide-react'
import { BrandMark } from './Brand'
import { Markdown } from './Markdown'
import { FileTypeIcon } from './Primitives'
import type { ArtifactView, AssistantItem, ToolView, UserItem } from '../chatModel'
import { fileDownloadUrl } from '../api'
import { cx, fileKind, formatBytes, formatClock, isPreviewable, stripAttachmentBlock, toolDisplayName } from '../utils'

function toolIcon(name: string) {
  if (name === 'run_command') return SquareTerminal
  if (name === 'publish_artifact') return PackageCheck
  if (name.startsWith('mcp__')) return Plug
  if (name === 'load_skill' || name === 'read_skill_resource') return BookOpen
  if (name.startsWith('web_') || name === 'browser') return Globe
  if (name.includes('file') || name === 'list_dir' || name === 'glob' || name === 'grep') return FileText
  return Wrench
}

function toolSummary(tool: ToolView): string {
  const args = tool.args || {}
  if (tool.name === 'run_command' && typeof args.command === 'string') {
    return args.command.split('\n')[0].slice(0, 90)
  }
  if (tool.name === 'publish_artifact' && typeof args.path === 'string') return args.path
  if (tool.name === 'load_skill' && typeof args.name === 'string') return args.name
  if (typeof args.path === 'string') return args.path
  const json = JSON.stringify(args)
  return json === '{}' ? '' : json.slice(0, 90)
}

export function ToolCard({ tool }: { tool: ToolView }) {
  const [open, setOpen] = useState(tool.status === 'error')
  const Icon = toolIcon(tool.name)
  const summary = toolSummary(tool)
  const output = tool.output || tool.liveOutput || ''
  const running = tool.status === 'running'
  const prettyArgs = useMemo(() => {
    if (!tool.args || Object.keys(tool.args).length === 0) return ''
    try {
      return JSON.stringify(tool.args, null, 2)
    } catch {
      return ''
    }
  }, [tool.args])
  return (
    <div className={cx('tool-card', `tool-${tool.status}`)}>
      <button type="button" className="tool-card-head" onClick={() => setOpen((v) => !v)} aria-expanded={open}>
        <span className="tool-icon">
          <Icon size={15} />
        </span>
        <span className="tool-name">{toolDisplayName(tool.name)}</span>
        {summary && <span className="tool-summary">{summary}</span>}
        <span className="tool-status">
          {running ? (
            <Loader2 size={15} className="spin tool-spinner" />
          ) : tool.status === 'error' ? (
            <XCircle size={15} className="tool-fail" />
          ) : (
            <CheckCircle2 size={15} className="tool-ok" />
          )}
          {!running && typeof tool.durationMs === 'number' && tool.durationMs > 0 && (
            <span className="tool-duration">{tool.durationMs < 1000 ? `${tool.durationMs}ms` : `${(tool.durationMs / 1000).toFixed(1)}s`}</span>
          )}
        </span>
        <ChevronDown size={15} className={cx('tool-chevron', open && 'open')} />
      </button>
      {open && (
        <div className="tool-card-body">
          {prettyArgs && (
            <div className="tool-section">
              <div className="tool-section-label">参数</div>
              <pre className="tool-pre">{prettyArgs}</pre>
            </div>
          )}
          <div className="tool-section">
            <div className="tool-section-label">{running ? '实时输出' : '执行结果'}</div>
            {output ? (
              <pre className="tool-pre tool-output">{output.length > 12000 ? `${output.slice(0, 12000)}\n…（已截断）` : output}</pre>
            ) : (
              <div className="tool-empty">{running ? '正在执行…' : '没有输出'}</div>
            )}
          </div>
        </div>
      )}
    </div>
  )
}

export function ArtifactCard({
  artifact,
  sid,
  onPreview,
}: {
  artifact: ArtifactView
  sid: string
  onPreview: (fileId: string) => void
}) {
  const kind = fileKind(artifact.contentType || '', artifact.name)
  const ready = !!artifact.fileId
  const previewable = ready && isPreviewable(kind)
  return (
    <div className="artifact-card">
      <FileTypeIcon name={artifact.name} contentType={artifact.contentType || ''} size="md" />
      <div className="artifact-info">
        <div className="artifact-name" title={artifact.name}>
          {artifact.name}
        </div>
        <div className="artifact-meta">
          {artifact.size ? formatBytes(artifact.size) : kind.toUpperCase()}
          {ready ? ` · ${kind.toUpperCase()}` : ' · 正在归档…'}
        </div>
      </div>
      <div className="artifact-actions">
        {previewable && artifact.fileId && (
          <button type="button" className="artifact-btn" onClick={() => onPreview(artifact.fileId!)}>
            <Eye size={14} /> 预览
          </button>
        )}
        {ready && artifact.fileId ? (
          <a className="artifact-btn artifact-btn-primary" href={fileDownloadUrl(sid, artifact.fileId)}>
            <Download size={14} /> 下载
          </a>
        ) : (
          <span className="artifact-btn artifact-btn-disabled">
            <Loader2 size={13} className="spin" /> 归档中
          </span>
        )}
      </div>
    </div>
  )
}

export function UserBubble({ item }: { item: UserItem }) {
  return (
    <div className="message-row message-user">
      <div className="user-bubble-wrap">
        {item.attachments.length > 0 && (
          <div className="user-attachments">
            {item.attachments.map((name, idx) => (
              <span key={`${name}-${idx}`} className="user-attachment-chip">
                <FileText size={13} /> {name}
              </span>
            ))}
          </div>
        )}
        <div className="user-bubble">{item.text}</div>
        {item.createdAt && <div className="message-time">{formatClock(item.createdAt)}</div>}
      </div>
    </div>
  )
}

export function AssistantAvatar() {
  return (
    <span className="assistant-avatar" aria-hidden="true">
      <BrandMark size={28} />
    </span>
  )
}

export function AssistantTurn({
  item,
  sid,
  onPreview,
}: {
  item: AssistantItem
  sid: string
  onPreview: (fileId: string) => void
}) {
  const [copied, setCopied] = useState(false)
  const text = item.blocks
    .filter((b): b is Extract<typeof b, { type: 'text' }> => b.type === 'text')
    .map((b) => b.text)
    .join('\n\n')
    .trim()
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1600)
    } catch {
      /* ignore */
    }
  }
  const showTyping = item.pending && item.blocks.length === 0 && !item.error
  const hasBody = item.blocks.length > 0 || item.artifacts.length > 0 || item.error || item.notice
  return (
    <div className="message-row message-assistant">
      <AssistantAvatar />
      <div className="assistant-content">
        {showTyping && (
          <div className="typing-indicator" aria-label="正在思考">
            <span />
            <span />
            <span />
          </div>
        )}
        {item.blocks.map((block, idx) => {
          if (block.type === 'thinking') {
            return (
              <details key={idx} className="thinking-block" open>
                <summary>思考过程</summary>
                <div className="thinking-text">{block.text}</div>
              </details>
            )
          }
          if (block.type === 'tool') {
            return <ToolCard key={`${block.tool.id}-${idx}`} tool={block.tool} />
          }
          if (!block.text.trim()) return null
          return <Markdown key={idx} content={stripAttachmentBlock(block.text)} />
        })}
        {item.artifacts.length > 0 && (
          <div className="artifact-section">
            <div className="artifact-section-title">
              <PackageCheck size={15} /> 已生成产物
            </div>
            <div className="artifact-grid">
              {item.artifacts.map((artifact) => (
                <ArtifactCard key={artifact.key} artifact={artifact} sid={sid} onPreview={onPreview} />
              ))}
            </div>
          </div>
        )}
        {item.notice && <div className="assistant-notice">{item.notice}</div>}
        {item.error && (
          <div className="assistant-error">
            <XCircle size={16} />
            <div>
              <strong>生成中断</strong>
              <p>{item.error}</p>
            </div>
          </div>
        )}
        {item.stopReason === 'cancelled' && !item.error && <div className="assistant-stopped">已停止生成</div>}
        {hasBody && !item.pending && text && (
          <div className="assistant-actions">
            <button type="button" className="assistant-action-btn" onClick={copy}>
              {copied ? <Check size={13} /> : <Copy size={13} />}
              {copied ? '已复制' : '复制回答'}
            </button>
          </div>
        )}
        {item.pending && item.blocks.length > 0 && (
          <div className="streaming-status">
            <span className="pulse-dot" /> 正在生成…
          </div>
        )}
      </div>
    </div>
  )
}
