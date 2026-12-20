import { useEffect, useMemo, useState } from 'react'
import { AlertTriangle, Download, Loader2 } from 'lucide-react'
import { Modal } from './Modal'
import { Markdown } from './Markdown'
import { FileTypeIcon } from './Primitives'
import { fileContentUrl, fileDownloadUrl } from '../api'
import type { FileView } from '../types'
import { fileKind, filePillLabel, formatBytes, isPreviewable, stripFrontmatter } from '../utils'

function parseCSV(text: string, delimiter: string): string[][] {
  const rows: string[][] = []
  let row: string[] = []
  let field = ''
  let inQuotes = false
  for (let i = 0; i < text.length; i++) {
    const ch = text[i]
    if (inQuotes) {
      if (ch === '"') {
        if (text[i + 1] === '"') {
          field += '"'
          i++
        } else {
          inQuotes = false
        }
      } else {
        field += ch
      }
    } else if (ch === '"') {
      inQuotes = true
    } else if (ch === delimiter) {
      row.push(field)
      field = ''
    } else if (ch === '\n' || ch === '\r') {
      if (ch === '\r' && text[i + 1] === '\n') i++
      row.push(field)
      field = ''
      if (row.some((cell) => cell.length > 0)) rows.push(row)
      row = []
      if (rows.length >= 200) return rows
    } else {
      field += ch
    }
  }
  if (field.length > 0 || row.length > 0) {
    row.push(field)
    if (row.some((cell) => cell.length > 0)) rows.push(row)
  }
  return rows
}

export function PreviewModal({ sid, file, open, onClose }: { sid: string; file: FileView | null; open: boolean; onClose: () => void }) {
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [text, setText] = useState('')
  const [blobUrl, setBlobUrl] = useState('')
  const [truncated, setTruncated] = useState(false)

  const kind = file ? fileKind(file.content_type, file.name) : 'other'

  useEffect(() => {
    if (!open || !file) return
    let cancelled = false
    let objectUrl = ''
    setLoading(true)
    setError('')
    setText('')
    setBlobUrl('')
    setTruncated(false)
    const load = async () => {
      try {
        if (!isPreviewable(kind)) {
          setLoading(false)
          return
        }
        const isText = ['markdown', 'table', 'code', 'text'].includes(kind)
        const url = fileContentUrl(sid, file.id, true, isText)
        const resp = await fetch(url, { credentials: 'include' })
        if (!resp.ok) {
          let message = `预览失败（${resp.status}）`
          try {
            const data = await resp.json()
            if (data?.error) message = data.error
          } catch {
            /* ignore parse error */
          }
          throw new Error(message)
        }
        if (cancelled) return
        if (isText) {
          const content = await resp.text()
          if (cancelled) return
          setTruncated(resp.headers.get('X-Preview-Truncated') === '1')
          setText(content)
        } else {
          const blob = await resp.blob()
          if (cancelled) return
          objectUrl = URL.createObjectURL(blob)
          setBlobUrl(objectUrl)
        }
      } catch (err) {
        if (!cancelled) setError(err instanceof Error ? err.message : '预览失败')
      } finally {
        if (!cancelled) setLoading(false)
      }
    }
    load()
    return () => {
      cancelled = true
      if (objectUrl) URL.revokeObjectURL(objectUrl)
    }
  }, [open, file, sid, kind])

  const csvRows = useMemo(() => {
    if (kind !== 'table' || !file) return []
    return parseCSV(text, file.name.toLowerCase().endsWith('.tsv') ? '\t' : ',')
  }, [kind, text, file])

  const prettyJSON = useMemo(() => {
    if (kind !== 'code' || !file) return ''
    const isJSON = file.name.toLowerCase().endsWith('.json') || file.content_type.includes('json')
    if (!isJSON) return text
    try {
      return JSON.stringify(JSON.parse(text), null, 2)
    } catch {
      return text
    }
  }, [kind, text, file])

  if (!file) return null
  return (
    <Modal
      open={open}
      onClose={onClose}
      size="xl"
      title={
        <span className="preview-title">
          <FileTypeIcon name={file.name} contentType={file.content_type} size="sm" />
          <span className="preview-title-name">{file.name}</span>
          <span className="preview-meta">
            {filePillLabel(file)} · {formatBytes(file.size)}
          </span>
        </span>
      }
      headerExtra={
        <a className="btn btn-dark btn-sm" href={fileDownloadUrl(sid, file.id)}>
          <Download size={14} /> 下载
        </a>
      }
    >
      <div className="preview-body">
        {loading && (
          <div className="preview-loading">
            <Loader2 size={22} className="spin" /> 正在加载预览…
          </div>
        )}
        {!loading && error && (
          <div className="preview-error">
            <AlertTriangle size={20} />
            <div>
              <strong>无法预览该文件</strong>
              <p>{error}</p>
            </div>
          </div>
        )}
        {!loading && !error && !isPreviewable(kind) && (
          <div className="preview-unavailable">
            <FileTypeIcon name={file.name} contentType={file.content_type} size="lg" />
            <h3>该文件类型暂不支持在线预览</h3>
            <p>可以下载后在本地使用对应应用打开。</p>
            <a className="btn btn-primary" href={fileDownloadUrl(sid, file.id)}>
              <Download size={15} /> 下载 {file.name}
            </a>
          </div>
        )}
        {!loading && !error && isPreviewable(kind) && (
          <>
            {truncated && (
              <div className="preview-truncated-note">
                <AlertTriangle size={14} /> 文件较大，仅预览前 512 KB 内容，下载可查看完整文件。
              </div>
            )}
            {kind === 'image' && blobUrl && <img className="preview-image" src={blobUrl} alt={file.name} />}
            {kind === 'pdf' && blobUrl && <iframe className="preview-pdf" src={blobUrl} title={file.name} />}
            {kind === 'markdown' && (
              <div className="preview-document">
                <Markdown content={file.name.toLowerCase() === 'skill.md' ? stripFrontmatter(text) : text} />
              </div>
            )}
            {kind === 'table' && (
              <div className="preview-table-wrap">
                {csvRows.length === 0 ? (
                  <pre className="preview-code">{text}</pre>
                ) : (
                  <table className="preview-table">
                    <thead>
                      <tr>
                        {csvRows[0].map((cell, idx) => (
                          <th key={idx}>{cell || ' '}</th>
                        ))}
                      </tr>
                    </thead>
                    <tbody>
                      {csvRows.slice(1).map((row, rIdx) => (
                        <tr key={rIdx}>
                          {csvRows[0].map((_, cIdx) => (
                            <td key={cIdx}>{row[cIdx] ?? ''}</td>
                          ))}
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
              </div>
            )}
            {(kind === 'code' || kind === 'text') && <pre className="preview-code">{prettyJSON || text || '（空文件）'}</pre>}
          </>
        )}
      </div>
    </Modal>
  )
}
