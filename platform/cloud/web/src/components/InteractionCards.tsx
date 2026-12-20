import { useMemo, useState } from 'react'
import { HelpCircle, Loader2, Send, ShieldAlert, ShieldCheck, X } from 'lucide-react'
import { cx, toolDisplayName } from '../utils'

type ApprovalPayload = {
  approval_id?: string
  tool_name?: string
  risk_level?: string
  summary?: string
  diff?: string
  args?: unknown
}

type AskOption = { label?: string; description?: string } | string

type AskQuestion = {
  id?: string
  header?: string
  question: string
  options?: AskOption[]
  multiple?: boolean
  allow_other?: boolean
}

type AskPayload = {
  ask_id?: string
  question?: string
  options?: AskOption[]
  multiple?: boolean
  allow_other?: boolean
  questions?: AskQuestion[]
}

export function ApprovalCards({
  approvals,
  onDecision,
}: {
  approvals: Record<string, unknown>[]
  onDecision: (id: string, approved: boolean) => Promise<void>
}) {
  const [busy, setBusy] = useState<Record<string, boolean>>({})
  if (!approvals.length) return null
  return (
    <div className="interaction-stack">
      {approvals.map((raw) => {
        const p = raw as ApprovalPayload
        const id = p.approval_id || ''
        if (!id) return null
        const isSubmitting = !!busy[id]
        const argsText = p.args ? JSON.stringify(p.args, null, 2) : ''
        const decide = async (approved: boolean) => {
          setBusy((prev) => ({ ...prev, [id]: true }))
          try {
            await onDecision(id, approved)
          } finally {
            setBusy((prev) => ({ ...prev, [id]: false }))
          }
        }
        return (
          <div key={id} className="interaction-card approval-card">
            <div className="interaction-head">
              <span className="interaction-icon amber">
                <ShieldAlert size={18} />
              </span>
              <div className="interaction-title-wrap">
                <div className="interaction-title">需要你的确认</div>
                <div className="interaction-subtitle">
                  Agent 想要调用 <strong>{toolDisplayName(p.tool_name || '')}</strong>
                  {p.risk_level && <span className={cx('risk-pill', `risk-${p.risk_level}`)}>{p.risk_level}</span>}
                </div>
              </div>
            </div>
            {p.summary && <div className="interaction-text">{p.summary}</div>}
            {argsText && argsText !== '{}' && (
              <details className="interaction-details">
                <summary>查看调用参数</summary>
                <pre>{argsText.length > 3000 ? `${argsText.slice(0, 3000)}\n…` : argsText}</pre>
              </details>
            )}
            {p.diff && (
              <details className="interaction-details">
                <summary>查看变更内容</summary>
                <pre>{p.diff}</pre>
              </details>
            )}
            <div className="interaction-actions">
              <button type="button" className="btn btn-ghost btn-sm" disabled={isSubmitting} onClick={() => decide(false)}>
                <X size={14} /> 拒绝
              </button>
              <button type="button" className="btn btn-primary btn-sm" disabled={isSubmitting} onClick={() => decide(true)}>
                {isSubmitting ? <Loader2 size={14} className="spin" /> : <ShieldCheck size={14} />} 允许执行
              </button>
            </div>
          </div>
        )
      })}
    </div>
  )
}

function normalizeOptions(options?: AskOption[]): Array<{ label: string; description?: string }> {
  if (!options) return []
  return options.map((opt) => (typeof opt === 'string' ? { label: opt } : { label: opt.label || '', description: opt.description }))
}

export function AskCards({
  asks,
  onSubmit,
}: {
  asks: Record<string, unknown>[]
  onSubmit: (id: string, payload: Record<string, unknown>) => Promise<void>
}) {
  if (!asks.length) return null
  return (
    <div className="interaction-stack">
      {asks.map((raw) => {
        const p = raw as AskPayload
        const id = p.ask_id || ''
        if (!id) return null
        return <AskCard key={id} askId={id} payload={p} onSubmit={onSubmit} />
      })}
    </div>
  )
}

function AskCard({
  askId,
  payload,
  onSubmit,
}: {
  askId: string
  payload: AskPayload
  onSubmit: (id: string, payload: Record<string, unknown>) => Promise<void>
}) {
  const questions: AskQuestion[] = useMemo(() => {
    if (payload.questions && payload.questions.length > 0) return payload.questions
    return [
      {
        id: 'answer',
        question: payload.question || '请补充信息',
        options: payload.options,
        multiple: payload.multiple,
        allow_other: payload.allow_other,
      },
    ]
  }, [payload])
  const structured = !!(payload.questions && payload.questions.length > 0)
  const [selected, setSelected] = useState<Record<string, string[]>>({})
  const [custom, setCustom] = useState<Record<string, string>>({})
  const [busy, setBusy] = useState(false)

  const toggle = (qid: string, label: string, multiple?: boolean) => {
    setSelected((prev) => {
      const cur = prev[qid] || []
      if (multiple) {
        return { ...prev, [qid]: cur.includes(label) ? cur.filter((v) => v !== label) : [...cur, label] }
      }
      return { ...prev, [qid]: cur.includes(label) ? [] : [label] }
    })
  }

  const submit = async (cancelled = false) => {
    setBusy(true)
    try {
      if (cancelled) {
        await onSubmit(askId, { cancelled: true })
        return
      }
      if (structured) {
        const answers = questions.map((q, idx) => {
          const qid = q.id || `q${idx}`
          return { id: qid, selected: selected[qid] || [], custom_text: (custom[qid] || '').trim() }
        })
        await onSubmit(askId, { answers })
      } else {
        const qid = questions[0].id || 'answer'
        const sel = selected[qid] || []
        const text = (custom[qid] || '').trim()
        const answer = text || sel.join('、')
        await onSubmit(askId, { answer })
      }
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="interaction-card ask-card">
      <div className="interaction-head">
        <span className="interaction-icon green">
          <HelpCircle size={18} />
        </span>
        <div className="interaction-title-wrap">
          <div className="interaction-title">Agent 需要你补充信息</div>
          <div className="interaction-subtitle">回答后对话会自动继续</div>
        </div>
      </div>
      <div className="ask-questions">
        {questions.map((q, idx) => {
          const qid = q.id || `q${idx}`
          const opts = normalizeOptions(q.options)
          const chosen = selected[qid] || []
          const allowOther = q.allow_other !== false || opts.length === 0
          return (
            <div key={qid} className="ask-question">
              <div className="ask-question-title">
                {q.header && <span className="ask-header-chip">{q.header}</span>}
                {q.question}
              </div>
              {opts.length > 0 && (
                <div className="ask-options">
                  {opts.map((opt) => (
                    <button
                      key={opt.label}
                      type="button"
                      className={cx('ask-option', chosen.includes(opt.label) && 'selected')}
                      onClick={() => toggle(qid, opt.label, q.multiple)}
                    >
                      <span className="ask-option-label">{opt.label}</span>
                      {opt.description && <span className="ask-option-desc">{opt.description}</span>}
                    </button>
                  ))}
                </div>
              )}
              {allowOther && (
                <input
                  className="input ask-input"
                  value={custom[qid] || ''}
                  onChange={(e) => setCustom((prev) => ({ ...prev, [qid]: e.target.value }))}
                  placeholder={opts.length > 0 ? '其他补充（可选）' : '输入你的回答…'}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' && !e.nativeEvent.isComposing) submit(false)
                  }}
                />
              )}
            </div>
          )
        })}
      </div>
      <div className="interaction-actions">
        <button type="button" className="btn btn-ghost btn-sm" disabled={busy} onClick={() => submit(true)}>
          取消
        </button>
        <button type="button" className="btn btn-primary btn-sm" disabled={busy} onClick={() => submit(false)}>
          {busy ? <Loader2 size={14} className="spin" /> : <Send size={14} />} 提交回答
        </button>
      </div>
    </div>
  )
}
