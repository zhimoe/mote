import { useEffect, useRef, type ChangeEvent, type KeyboardEvent } from 'react'
import { ArrowUp, AlertCircle, CheckCircle2, Loader2, Paperclip, SlidersHorizontal, Square, X } from 'lucide-react'
import { FileTypeIcon } from './Primitives'
import { cx, formatBytes, toolDisplayName } from '../utils'

export type Attachment = {
  key: string
  name: string
  size: number
  contentType: string
  status: 'uploading' | 'done' | 'error'
  progress: number
  fileId?: string
  error?: string
}

type ComposerProps = {
  value: string
  onChange: (value: string) => void
  onSend: () => void
  onStop: () => void
  onFiles: (files: File[]) => void
  attachments: Attachment[]
  onRemoveAttachment: (key: string) => void
  streaming: boolean
  sending: boolean
  disabled?: boolean
  skillCount: number
  mcpCount: number
  onOpenConfig: () => void
  dragging: boolean
  maxUploadBytes?: number
  placeholder?: string
}

export function Composer({
  value,
  onChange,
  onSend,
  onStop,
  onFiles,
  attachments,
  onRemoveAttachment,
  streaming,
  sending,
  disabled,
  skillCount,
  mcpCount,
  onOpenConfig,
  dragging,
  maxUploadBytes,
  placeholder,
}: ComposerProps) {
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const fileInputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    const el = textareaRef.current
    if (!el) return
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, 208)}px`
  }, [value])

  const uploading = attachments.some((a) => a.status === 'uploading')
  const canSend = !disabled && !sending && !uploading && (value.trim().length > 0 || attachments.some((a) => a.status === 'done')) && !streaming

  const submit = () => {
    if (streaming) return
    if (canSend) onSend()
  }

  const onKeyDown = (ev: KeyboardEvent<HTMLTextAreaElement>) => {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.nativeEvent.isComposing) {
      ev.preventDefault()
      submit()
    }
  }

  const pickFiles = (ev: ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(ev.target.files || [])
    if (files.length) onFiles(files)
    ev.target.value = ''
  }

  return (
    <div className="composer-zone">
      {dragging && (
        <div className="drop-overlay">
          <div className="drop-overlay-card">
            <Paperclip size={26} />
            <strong>松开鼠标，上传文件到当前对话</strong>
            <span>{maxUploadBytes ? `单个文件最大 ${formatBytes(maxUploadBytes)}` : '支持 CSV、表格、文档、图片等'}</span>
          </div>
        </div>
      )}
      <div className={cx('composer', streaming && 'composer-streaming')}>
        {attachments.length > 0 && (
          <div className="composer-attachments">
            {attachments.map((att) => (
              <div key={att.key} className={cx('attachment-chip', att.status === 'error' && 'attachment-error')}>
                <FileTypeIcon name={att.name} contentType={att.contentType} size="sm" />
                <div className="attachment-chip-text">
                  <span className="attachment-name">{att.name}</span>
                  <span className="attachment-meta">
                    {att.status === 'uploading' ? (
                      <>
                        上传中 {att.progress}%
                        <span className="attachment-progress">
                          <span style={{ width: `${att.progress}%` }} />
                        </span>
                      </>
                    ) : att.status === 'error' ? (
                      <span className="attachment-err-text">
                        <AlertCircle size={11} /> {att.error || '上传失败'}
                      </span>
                    ) : (
                      <>
                        <CheckCircle2 size={11} /> {formatBytes(att.size)}
                      </>
                    )}
                  </span>
                </div>
                {att.status === 'uploading' && <Loader2 size={14} className="spin attachment-status-icon" />}
                <button type="button" className="attachment-remove" onClick={() => onRemoveAttachment(att.key)} aria-label={`移除 ${att.name}`}>
                  <X size={13} />
                </button>
              </div>
            ))}
          </div>
        )}
        <textarea
          ref={textareaRef}
          className="composer-input"
          value={value}
          onChange={(e) => onChange(e.target.value)}
          onKeyDown={onKeyDown}
          rows={1}
          placeholder={placeholder || '给 Mote 发送消息，描述你的任务…'}
          aria-label="消息输入框"
        />
        <div className="composer-footer">
          <div className="composer-tools">
            <input ref={fileInputRef} type="file" multiple hidden onChange={pickFiles} />
            <button
              type="button"
              className="composer-tool-btn"
              onClick={() => fileInputRef.current?.click()}
              title="上传文件"
              aria-label="上传文件"
              disabled={disabled}
            >
              <Paperclip size={18} />
            </button>
            <button type="button" className="composer-config-btn" onClick={onOpenConfig} title="配置本次对话的技能与 MCP">
              <SlidersHorizontal size={15} />
              <span>
                技能 {skillCount} · MCP {mcpCount}
              </span>
            </button>
          </div>
          <div className="composer-right">
            <span className="composer-hint">Enter 发送 · Shift + Enter 换行</span>
            {streaming ? (
              <button type="button" className="send-btn stop-btn" onClick={onStop} aria-label="停止生成" title="停止生成">
                <Square size={15} fill="currentColor" />
              </button>
            ) : (
              <button type="button" className="send-btn" onClick={submit} disabled={!canSend} aria-label="发送消息" title="发送">
                {sending ? <Loader2 size={18} className="spin" /> : <ArrowUp size={19} strokeWidth={2.4} />}
              </button>
            )}
          </div>
        </div>
      </div>
      <div className="composer-disclaimer">Mote Cloud 可能会出错，请核对重要信息与生成的文件。</div>
    </div>
  )
}

export function describeTool(name: string): string {
  return toolDisplayName(name)
}
