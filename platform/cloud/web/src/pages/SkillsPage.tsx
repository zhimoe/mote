import { useEffect, useRef, useState, type DragEvent } from 'react'
import {
  BookOpen,
  Eye,
  FileArchive,
  Loader2,
  Plus,
  ShieldCheck,
  Sparkles,
  Trash2,
  UploadCloud,
} from 'lucide-react'
import { skillsApi } from '../api'
import type { RuntimeSkill, SkillView } from '../types'
import { Markdown } from '../components/Markdown'
import { Modal } from '../components/Modal'
import { PageHeading, SettingsTabs, Switch, EmptyState } from '../components/Primitives'
import { useAuth } from '../context/AuthContext'
import { useToast } from '../context/ToastContext'
import { cx, formatBytes, formatDateTime, stripFrontmatter } from '../utils'

export default function SkillsPage() {
  const { capabilities } = useAuth()
  const { toast, success, error: toastError } = useToast()
  const [skills, setSkills] = useState<SkillView[]>([])
  const [builtin, setBuiltin] = useState<RuntimeSkill[]>([])
  const [loading, setLoading] = useState(true)
  const [uploading, setUploading] = useState<{ name: string; progress: number } | null>(null)
  const [dragOver, setDragOver] = useState(false)
  const [detail, setDetail] = useState<SkillView | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [deleteTarget, setDeleteTarget] = useState<SkillView | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [toggling, setToggling] = useState<Record<string, boolean>>({})
  const inputRef = useRef<HTMLInputElement>(null)
  const maxBytes = capabilities?.limits.max_skill_bytes || 8 * 1024 * 1024

  const load = async () => {
    try {
      const data = await skillsApi.list()
      setSkills(data.skills || [])
      setBuiltin(data.builtin || [])
    } catch (err) {
      toastError(err instanceof Error ? err.message : '加载技能失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    load()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const uploadFile = async (file: File) => {
    if (uploading) return
    const lower = file.name.toLowerCase()
    if (!lower.endsWith('.zip') && !lower.endsWith('.md')) {
      toastError('仅支持上传 .zip 技能包或 SKILL.md / .md 文件')
      return
    }
    if (file.size > maxBytes) {
      toastError(`技能文件不能超过 ${formatBytes(maxBytes)}`)
      return
    }
    setUploading({ name: file.name, progress: 0 })
    try {
      const uploaded = await skillsApi.upload(file, (percent) => setUploading({ name: file.name, progress: percent }))
      success(`技能「${uploaded.name}」已保存`)
      await load()
      setDetail(uploaded)
      if (capabilities) refreshUsageHint()
    } catch (err) {
      toastError(err instanceof Error ? err.message : '上传技能失败')
    } finally {
      setUploading(null)
    }
  }

  const refreshUsageHint = () => {
    // AuthContext usage is refreshed on the account page; nothing else required here.
  }

  const openDetail = async (skill: SkillView) => {
    setDetailLoading(true)
    try {
      const full = await skillsApi.get(skill.id)
      setDetail(full)
    } catch (err) {
      toastError(err instanceof Error ? err.message : '加载技能详情失败')
    } finally {
      setDetailLoading(false)
    }
  }

  const toggleSkill = async (skill: SkillView, enabled: boolean) => {
    setToggling((prev) => ({ ...prev, [skill.id]: true }))
    setSkills((prev) => prev.map((s) => (s.id === skill.id ? { ...s, enabled } : s)))
    try {
      const updated = await skillsApi.setEnabled(skill.id, enabled)
      setSkills((prev) => prev.map((s) => (s.id === skill.id ? updated : s)))
      toast(enabled ? `已启用「${skill.name}」` : `已停用「${skill.name}」`, 'success')
    } catch (err) {
      setSkills((prev) => prev.map((s) => (s.id === skill.id ? { ...s, enabled: !enabled } : s)))
      toastError(err instanceof Error ? err.message : '更新失败')
    } finally {
      setToggling((prev) => ({ ...prev, [skill.id]: false }))
    }
  }

  const confirmDelete = async () => {
    if (!deleteTarget) return
    setDeleting(true)
    try {
      await skillsApi.remove(deleteTarget.id)
      setSkills((prev) => prev.filter((s) => s.id !== deleteTarget.id))
      if (detail?.id === deleteTarget.id) setDetail(null)
      success(`已删除技能「${deleteTarget.name}」`)
      setDeleteTarget(null)
    } catch (err) {
      toastError(err instanceof Error ? err.message : '删除失败')
    } finally {
      setDeleting(false)
    }
  }

  const onDrop = (ev: DragEvent) => {
    ev.preventDefault()
    setDragOver(false)
    const file = ev.dataTransfer.files?.[0]
    if (file) uploadFile(file)
  }

  return (
    <div className="settings-page">
      <PageHeading
        title="技能库"
        description="上传你自己的 SKILL.md 或 zip 技能包。技能会在对话开始时装入隔离沙箱，Agent 按需加载并执行其中说明。"
        actions={
          <button type="button" className="btn btn-primary" onClick={() => inputRef.current?.click()} disabled={!!uploading}>
            {uploading ? <Loader2 size={16} className="spin" /> : <Plus size={16} />}
            {uploading ? `上传中 ${uploading.progress}%` : '上传技能'}
          </button>
        }
      />
      <SettingsTabs />

      <input
        ref={inputRef}
        type="file"
        accept=".zip,.md,text/markdown,application/zip"
        hidden
        onChange={(e) => {
          const file = e.target.files?.[0]
          if (file) uploadFile(file)
          e.target.value = ''
        }}
      />

      <div
        className={cx('upload-zone', dragOver && 'drag-over', uploading && 'uploading')}
        onClick={() => !uploading && inputRef.current?.click()}
        onDragOver={(e) => {
          e.preventDefault()
          setDragOver(true)
        }}
        onDragLeave={() => setDragOver(false)}
        onDrop={onDrop}
        role="button"
        tabIndex={0}
        onKeyDown={(e) => e.key === 'Enter' && inputRef.current?.click()}
      >
        <span className="upload-zone-icon">{uploading ? <Loader2 size={24} className="spin" /> : <UploadCloud size={24} />}</span>
        <div className="upload-zone-text">
          <strong>{uploading ? `正在上传 ${uploading.name}` : '拖拽技能文件到此处，或点击上传'}</strong>
          <span>
            支持 <code>SKILL.md</code> 或包含 <code>SKILL.md</code> 的 <code>.zip</code> 包（单文件 ≤ {formatBytes(maxBytes)}，解压 ≤ 16 MiB）。同名技能会更新为新版本。
          </span>
        </div>
        {uploading && (
          <div className="upload-progress">
            <span style={{ width: `${uploading.progress}%` }} />
          </div>
        )}
      </div>

      <section className="section-block">
        <div className="section-head">
          <h2>
            <Sparkles size={17} /> 我的技能 <span className="count-pill">{skills.length}</span>
          </h2>
          <span className="section-hint">默认在新对话中启用；可在「会话配置」里按对话勾选</span>
        </div>
        {loading ? (
          <div className="cards-loading">
            <Loader2 size={20} className="spin" /> 加载中…
          </div>
        ) : skills.length === 0 ? (
          <EmptyState
            icon={<BookOpen size={26} />}
            title="还没有上传个人技能"
            description="技能是一份带 YAML frontmatter 的 SKILL.md，可附带脚本、模板与参考资料。上传后 Agent 会通过 load_skill 按需读取。"
            action={
              <button type="button" className="btn btn-primary btn-sm" onClick={() => inputRef.current?.click()}>
                <UploadCloud size={15} /> 上传第一个技能
              </button>
            }
          />
        ) : (
          <div className="card-grid">
            {skills.map((skill) => (
              <article key={skill.id} className={cx('entity-card skill-card', !skill.enabled && 'is-disabled')}>
                <div className="entity-card-top">
                  <span className="entity-icon green">
                    <Sparkles size={19} />
                  </span>
                  <div className="entity-title-wrap">
                    <div className="entity-name">{skill.name}</div>
                    <div className="entity-sub">
                      <code>{skill.slug}</code> · v{skill.version}
                    </div>
                  </div>
                  <Switch checked={skill.enabled} onChange={(v) => toggleSkill(skill, v)} disabled={!!toggling[skill.id]} label={`启用 ${skill.name}`} />
                </div>
                <p className="entity-desc">{skill.description || '该技能暂无描述，Agent 仍可通过名称加载 SKILL.md。'}</p>
                <div className="entity-meta">
                  <span className="meta-chip">
                    <FileArchive size={13} /> {skill.file_count} 个文件
                  </span>
                  <span className="meta-chip">{formatBytes(skill.size_bytes)}</span>
                  <span className="meta-chip">更新于 {formatDateTime(skill.updated_at)}</span>
                </div>
                <div className="entity-actions">
                  <button type="button" className="btn btn-ghost btn-sm" onClick={() => openDetail(skill)}>
                    <Eye size={14} /> 查看说明
                  </button>
                  <button type="button" className="btn btn-ghost btn-sm btn-danger-text" onClick={() => setDeleteTarget(skill)}>
                    <Trash2 size={14} /> 删除
                  </button>
                </div>
              </article>
            ))}
          </div>
        )}
      </section>

      <section className="section-block">
        <div className="section-head">
          <h2>
            <ShieldCheck size={17} /> 系统内置技能 <span className="count-pill">{builtin.length}</span>
          </h2>
          <span className="section-hint">随 Mote 内核提供，所有对话始终可用（只读）</span>
        </div>
        <div className="builtin-grid">
          {builtin.map((skill) => (
            <div key={skill.name} className="builtin-card">
              <span className="builtin-icon">
                <BookOpen size={17} />
              </span>
              <div>
                <div className="builtin-name">
                  {skill.name} <span className="tag tag-muted">内置</span>
                </div>
                <div className="builtin-desc">{skill.description || 'Mote 内置技能'}</div>
              </div>
            </div>
          ))}
        </div>
      </section>

      <Modal open={!!detail} onClose={() => setDetail(null)} title={detail?.name || '技能详情'} subtitle={detail ? `${detail.slug} · v${detail.version} · ${detail.file_count} 个文件` : ''} size="lg">
        {detail && (
          <div className="skill-detail">
            {detail.description && <p className="skill-detail-desc">{detail.description}</p>}
            {detail.files && detail.files.length > 0 && (
              <div className="skill-file-list">
                {detail.files.map((f) => (
                  <span key={f.path} className="skill-file-chip">
                    {f.path} <em>{formatBytes(f.size)}</em>
                  </span>
                ))}
              </div>
            )}
            <div className="skill-md-panel">
              <div className="skill-md-head">SKILL.md</div>
              <div className="preview-document">
                <Markdown content={stripFrontmatter(detail.skill_md || '') || '（无法读取 SKILL.md）'} />
              </div>
            </div>
          </div>
        )}
      </Modal>

      <Modal
        open={!!deleteTarget}
        onClose={() => !deleting && setDeleteTarget(null)}
        title="删除技能"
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
          确定删除技能「<strong>{deleteTarget?.name}</strong>」吗？已选择该技能的对话会在下一条消息发送前自动移除它。
        </p>
      </Modal>
    </div>
  )
}
