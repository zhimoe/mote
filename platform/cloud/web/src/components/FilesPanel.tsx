import { useMemo, useState } from 'react'
import { Download, Eye, Files, FolderOpen, PackageCheck, X } from 'lucide-react'
import { Modal } from './Modal'
import { FileTypeIcon } from './Primitives'
import { fileDownloadUrl } from '../api'
import type { FileView } from '../types'
import { cx, fileKind, filePillLabel, formatBytes, formatDateTime, isPreviewable } from '../utils'

export function FilesPanel({
  open,
  onClose,
  files,
  sid,
  onPreview,
}: {
  open: boolean
  onClose: () => void
  files: FileView[]
  sid: string
  onPreview: (fileId: string) => void
}) {
  const [tab, setTab] = useState<'outputs' | 'inputs'>('outputs')
  const outputs = useMemo(() => files.filter((f) => f.kind === 'output'), [files])
  const inputs = useMemo(() => files.filter((f) => f.kind === 'input'), [files])
  const list = tab === 'outputs' ? outputs : inputs

  return (
    <Modal open={open} onClose={onClose} title="文件与产物" subtitle="本对话上传的输入文件与 Agent 生成的全部产物" size="md" variant="drawer">
      <div className="files-panel-tabs">
        <button type="button" className={cx('files-tab', tab === 'outputs' && 'active')} onClick={() => setTab('outputs')}>
          <PackageCheck size={15} /> 产物 <span>{outputs.length}</span>
        </button>
        <button type="button" className={cx('files-tab', tab === 'inputs' && 'active')} onClick={() => setTab('inputs')}>
          <FolderOpen size={15} /> 上传文件 <span>{inputs.length}</span>
        </button>
      </div>
      {list.length === 0 ? (
        <div className="files-empty">
          <Files size={26} />
          <h3>{tab === 'outputs' ? '还没有生成的产物' : '还没有上传文件'}</h3>
          <p>{tab === 'outputs' ? '让 Agent 生成报告、表格、图表或文档，并发布为产物后会显示在这里。' : '在输入框左下角点击回形针，或直接把文件拖进对话。'}</p>
        </div>
      ) : (
        <div className="files-list">
          {list.map((file) => {
            const kind = fileKind(file.content_type, file.name)
            return (
              <div key={file.id} className="file-row">
                <FileTypeIcon name={file.name} contentType={file.content_type} />
                <div className="file-row-main">
                  <div className="file-row-name" title={file.name}>
                    {file.name}
                  </div>
                  <div className="file-row-meta">
                    {formatBytes(file.size)} · {filePillLabel(file)} · {formatDateTime(file.created_at)}
                    {file.status === 'uploaded' && <span className="file-status-note"> · 待随消息发送</span>}
                  </div>
                </div>
                <div className="file-row-actions">
                  {isPreviewable(kind) && (
                    <button type="button" className="icon-btn" onClick={() => onPreview(file.id)} title="预览">
                      <Eye size={16} />
                    </button>
                  )}
                  <a className="icon-btn" href={fileDownloadUrl(sid, file.id)} title="下载">
                    <Download size={16} />
                  </a>
                </div>
              </div>
            )
          })}
        </div>
      )}
      <div className="drawer-footnote">
        <X size={13} /> 关闭面板不会中断正在进行的任务
      </div>
    </Modal>
  )
}
