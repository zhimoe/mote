import { useState, type FormEvent } from 'react'
import { Link, Navigate, useLocation, useNavigate } from 'react-router-dom'
import {
  ArrowRight,
  BookOpen,
  CloudCog,
  Database,
  Eye,
  EyeOff,
  Loader2,
  MessageSquareText,
  PackageCheck,
  Plug,
  ShieldCheck,
  UploadCloud,
} from 'lucide-react'
import { BrandMark } from '../components/Brand'
import { useAuth } from '../context/AuthContext'

const FEATURES = [
  { icon: MessageSquareText, title: '像聊天一样交付任务', desc: '多轮对话、流式输出、工具调用过程透明可见' },
  { icon: UploadCloud, title: '上传文件，沙箱内分析', desc: 'CSV、表格、文档直接交给隔离的 Mote Agent 工作区' },
  { icon: PackageCheck, title: '产物在线预览与下载', desc: '报告、图表、表格自动归档，刷新或切换实例后依然可取回' },
  { icon: Plug, title: '个人 MCP 与技能库', desc: '上传 SKILL.md / zip 技能包，配置远程 MCP 服务与凭据' },
]

export default function AuthPage({ mode }: { mode: 'login' | 'register' }) {
  const { user, login, register, loading } = useAuth()
  const navigate = useNavigate()
  const location = useLocation()
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [name, setName] = useState('')
  const [showPassword, setShowPassword] = useState(false)
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)

  if (!loading && user) {
    const from = (location.state as { from?: string } | null)?.from
    return <Navigate to={from && from !== '/login' && from !== '/register' ? from : '/'} replace />
  }

  const onSubmit = async (ev: FormEvent) => {
    ev.preventDefault()
    setError('')
    if (!email.trim() || !password) {
      setError('请填写邮箱和密码')
      return
    }
    if (mode === 'register' && password.length < 8) {
      setError('密码至少需要 8 个字符')
      return
    }
    setSubmitting(true)
    try {
      if (mode === 'login') await login(email.trim(), password)
      else await register(email.trim(), password, name.trim())
      const from = (location.state as { from?: string } | null)?.from
      navigate(from && from !== '/login' && from !== '/register' ? from : '/', { replace: true })
    } catch (err) {
      setError(err instanceof Error ? err.message : '操作失败，请稍后重试')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div className="auth-page">
      <section className="auth-visual">
        <div className="auth-visual-orb auth-orb-1" />
        <div className="auth-visual-orb auth-orb-2" />
        <div className="auth-visual-inner">
          <div className="auth-brand">
            <span className="auth-brand-mark">
              <BrandMark size={40} />
            </span>
            <div>
              <div className="auth-brand-name">Mote Cloud</div>
              <div className="auth-brand-sub">云端智能体工作台</div>
            </div>
          </div>
          <div className="auth-hero">
            <div className="auth-eyebrow">CHAT · ANALYZE · DELIVER</div>
            <h1>
              把任务交给云端 Agent，
              <br />
              拿回<em>可交付</em>的结果。
            </h1>
            <p>基于 Mote 内核构建的多实例云端智能体平台。对话、文件、产物、技能与 MCP，一个工作台全部完成。</p>
          </div>
          <div className="auth-features">
            {FEATURES.map((f) => {
              const Icon = f.icon
              return (
                <div key={f.title} className="auth-feature">
                  <span className="auth-feature-icon">
                    <Icon size={18} />
                  </span>
                  <div>
                    <div className="auth-feature-title">{f.title}</div>
                    <div className="auth-feature-desc">{f.desc}</div>
                  </div>
                </div>
              )
            })}
          </div>
          <div className="auth-stack">
            <span>
              <CloudCog size={13} /> 无状态多实例
            </span>
            <span>
              <Database size={13} /> MySQL
            </span>
            <span>
              <ShieldCheck size={13} /> Redis Cluster
            </span>
            <span>
              <PackageCheck size={13} /> 腾讯 COS
            </span>
          </div>
        </div>
      </section>

      <section className="auth-form-side">
        <div className="auth-card">
          <div className="auth-card-mobile-brand">
            <BrandMark size={36} />
            <span>Mote Cloud</span>
          </div>
          <div className="auth-card-eyebrow">{mode === 'login' ? 'WELCOME BACK' : 'GET STARTED'}</div>
          <h2>{mode === 'login' ? '登录到工作台' : '创建你的账号'}</h2>
          <p className="auth-card-sub">
            {mode === 'login' ? '继续你的对话、文件与个人技能配置。' : '注册后即可获得个人技能库与 MCP 配置空间，开始第一段对话。'}
          </p>
          <form onSubmit={onSubmit} className="auth-form">
            {mode === 'register' && (
              <label className="field">
                <span className="field-label">昵称</span>
                <input
                  className="input"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="怎么称呼你（可选）"
                  autoComplete="name"
                  maxLength={80}
                />
              </label>
            )}
            <label className="field">
              <span className="field-label">邮箱</span>
              <input
                className="input"
                type="email"
                value={email}
                onChange={(e) => setEmail(e.target.value)}
                placeholder="you@example.com"
                autoComplete="email"
                required
              />
            </label>
            <label className="field">
              <span className="field-label">密码</span>
              <div className="password-wrap">
                <input
                  className="input"
                  type={showPassword ? 'text' : 'password'}
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  placeholder={mode === 'register' ? '至少 8 个字符' : '输入密码'}
                  autoComplete={mode === 'register' ? 'new-password' : 'current-password'}
                  required
                />
                <button type="button" className="password-toggle" onClick={() => setShowPassword((v) => !v)} aria-label={showPassword ? '隐藏密码' : '显示密码'}>
                  {showPassword ? <EyeOff size={17} /> : <Eye size={17} />}
                </button>
              </div>
            </label>
            {error && <div className="auth-error">{error}</div>}
            <button type="submit" className="btn btn-primary auth-submit" disabled={submitting}>
              {submitting ? <Loader2 size={17} className="spin" /> : null}
              {mode === 'login' ? '登录' : '注册并进入'}
              {!submitting && <ArrowRight size={17} />}
            </button>
          </form>
          <div className="auth-switch">
            {mode === 'login' ? (
              <>
                还没有账号？<Link to="/register">立即注册</Link>
              </>
            ) : (
              <>
                已有账号？<Link to="/login">直接登录</Link>
              </>
            )}
          </div>
          <div className="auth-legal">
            <BookOpen size={13} /> 登录即表示你了解：Agent 生成的内容可能需要人工核对，请勿上传超出授权范围的敏感数据。
          </div>
        </div>
      </section>
    </div>
  )
}
