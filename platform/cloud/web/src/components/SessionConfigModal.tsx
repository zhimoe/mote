import { useEffect, useState } from 'react'
import { BookOpen, Check, Loader2, Plug } from 'lucide-react'
import { Modal } from './Modal'
import { mcpApi, sessionsApi, skillsApi } from '../api'
import type { MCPView, RuntimeSkill, SessionDetail, SessionView, SkillView } from '../types'
import { cx } from '../utils'

export function SessionConfigModal({
  open,
  onClose,
  detail,
  onSaved,
}: {
  open: boolean
  onClose: () => void
  detail: SessionDetail
  onSaved: (session: SessionView, message: string) => void
}) {
  const [skills, setSkills] = useState<SkillView[]>([])
  const [builtin, setBuiltin] = useState<RuntimeSkill[]>([])
  const [mcps, setMcps] = useState<MCPView[]>([])
  const [selectedSkills, setSelectedSkills] = useState<string[]>(detail.session.selected_skill_ids)
  const [selectedMcps, setSelectedMcps] = useState<string[]>(detail.session.selected_mcp_ids)
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (!open) return
    setSelectedSkills(detail.session.selected_skill_ids)
    setSelectedMcps(detail.session.selected_mcp_ids)
    setError('')
    setLoading(true)
    Promise.all([skillsApi.list(), mcpApi.list()])
      .then(([skillResp, mcpResp]) => {
        setSkills((skillResp.skills || []).filter((s) => s.enabled))
        setBuiltin(skillResp.builtin || [])
        setMcps((mcpResp.servers || []).filter((m) => m.enabled))
      })
      .catch((err) => setError(err instanceof Error ? err.message : '加载配置失败'))
      .finally(() => setLoading(false))
  }, [open, detail.session.id, detail.session.selected_skill_ids, detail.session.selected_mcp_ids])

  const toggle = (list: string[], id: string, setList: (next: string[]) => void) => {
    setList(list.includes(id) ? list.filter((x) => x !== id) : [...list, id])
  }

  const save = async () => {
    setSaving(true)
    setError('')
    try {
      const updated = await sessionsApi.patch(detail.session.id, {
        selected_skill_ids: selectedSkills,
        selected_mcp_ids: selectedMcps,
      })
      onSaved(updated, '会话配置已保存，将在下一条消息生效')
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败')
    } finally {
      setSaving(false)
    }
  }

  return (
    <Modal
      open={open}
      onClose={onClose}
      title="会话配置"
      subtitle="选择本次对话可用的技能与 MCP 服务。修改会在下一条消息发送前自动应用到沙箱。"
      size="lg"
      footer={
        <>
          <button type="button" className="btn btn-ghost" onClick={onClose} disabled={saving}>
            取消
          </button>
          <button type="button" className="btn btn-primary" onClick={save} disabled={saving || loading || detail.state.busy}>
            {saving ? <Loader2 size={15} className="spin" /> : <Check size={15} />} 保存配置
          </button>
        </>
      }
    >
      {detail.state.busy && <div className="inline-note amber">当前对话正在生成中，停止或等待完成后再修改配置。</div>}
      {error && <div className="inline-note error">{error}</div>}
      {loading ? (
        <div className="modal-loading">
          <Loader2 size={20} className="spin" /> 正在加载技能与 MCP 配置…
        </div>
      ) : (
        <div className="config-sections">
          <section>
            <div className="config-section-head">
              <BookOpen size={16} />
              <h3>技能 Skills</h3>
              <span className="count-pill">{selectedSkills.length + builtin.length} 已启用</span>
            </div>
            <div className="config-list">
              {builtin.map((s) => (
                <label key={`builtin-${s.name}`} className="config-row config-row-locked">
                  <input type="checkbox" checked disabled />
                  <span className="config-check" />
                  <span className="config-row-main">
                    <span className="config-row-title">
                      {s.name} <span className="tag tag-muted">系统内置</span>
                    </span>
                    <span className="config-row-desc">{s.description}</span>
                  </span>
                </label>
              ))}
              {skills.map((s) => {
                const checked = selectedSkills.includes(s.id)
                return (
                  <button
                    key={s.id}
                    type="button"
                    className={cx('config-row config-row-button', checked && 'checked')}
                    onClick={() => toggle(selectedSkills, s.id, setSelectedSkills)}
                  >
                    <span className={cx('checkbox-visual', checked && 'checked')}>{checked && <Check size={13} />}</span>
                    <span className="config-row-main">
                      <span className="config-row-title">
                        {s.name} <span className="tag tag-green">个人技能</span>
                      </span>
                      <span className="config-row-desc">{s.description || '暂无描述'}</span>
                    </span>
                  </button>
                )
              })}
              {skills.length === 0 && (
                <div className="config-empty">
                  还没有启用的个人技能。前往「技能库」上传 SKILL.md 或 zip 技能包。
                </div>
              )}
            </div>
          </section>
          <section>
            <div className="config-section-head">
              <Plug size={16} />
              <h3>MCP 服务</h3>
              <span className="count-pill">{selectedMcps.length} 已启用</span>
            </div>
            <div className="config-list">
              {mcps.map((m) => {
                const checked = selectedMcps.includes(m.id)
                return (
                  <button
                    key={m.id}
                    type="button"
                    className={cx('config-row config-row-button', checked && 'checked')}
                    onClick={() => toggle(selectedMcps, m.id, setSelectedMcps)}
                  >
                    <span className={cx('checkbox-visual', checked && 'checked')}>{checked && <Check size={13} />}</span>
                    <span className="config-row-main">
                      <span className="config-row-title">
                        {m.name} <span className="tag tag-blue">{m.transport.toUpperCase()}</span>
                      </span>
                      <span className="config-row-desc">{m.url || m.command}</span>
                    </span>
                  </button>
                )
              })}
              {mcps.length === 0 && (
                <div className="config-empty">
                  还没有启用的 MCP 服务。前往「MCP 服务」添加远程 MCP 地址与凭据。
                </div>
              )}
            </div>
          </section>
        </div>
      )}
    </Modal>
  )
}
