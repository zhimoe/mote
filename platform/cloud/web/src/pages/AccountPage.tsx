import { useEffect } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import {
  BookOpen,
  CheckCircle2,
  CloudCog,
  Database,
  FileStack,
  FolderOpen,
  HardDrive,
  LogOut,
  Mail,
  Plug,
  ShieldCheck,
  Sparkles,
  UserRound,
  XCircle,
} from 'lucide-react'
import { PageHeading, SettingsTabs } from '../components/Primitives'
import { useAuth } from '../context/AuthContext'
import { formatBytes, formatDateTime, initialOf } from '../utils'

export default function AccountPage() {
  const { user, usage, capabilities, logout, refreshMe } = useAuth()
  const navigate = useNavigate()

  useEffect(() => {
    refreshMe()
  }, [refreshMe])

  const stats = [
    { icon: FileStack, label: '对话数', value: String(usage?.sessions ?? 0), hint: '累计创建' },
    { icon: FolderOpen, label: '文件与产物', value: String(usage?.files ?? 0), hint: '输入与输出合计' },
    { icon: HardDrive, label: '对象存储占用', value: formatBytes(usage?.storage_bytes ?? 0), hint: '腾讯 COS 归档' },
    { icon: BookOpen, label: '个人技能', value: String(usage?.skills ?? 0), hint: 'SKILL.md / zip' },
    { icon: Plug, label: 'MCP 服务', value: String(usage?.mcp_servers ?? 0), hint: '远程工具连接' },
  ]

  const handleLogout = async () => {
    await logout()
    navigate('/login', { replace: true })
  }

  return (
    <div className="settings-page">
      <PageHeading title="个人中心" description="管理账号信息，查看个人用量与当前部署能力。" />
      <SettingsTabs />

      <div className="account-grid">
        <section className="account-card profile-card">
          <div className="profile-top">
            <span className="avatar avatar-xl">{initialOf(user?.name || '', user?.email || '')}</span>
            <div className="profile-info">
              <div className="profile-name">{user?.name || '未设置昵称'}</div>
              <div className="profile-email">
                <Mail size={14} /> {user?.email}
              </div>
              <div className="profile-since">加入于 {formatDateTime(user?.created_at)}</div>
            </div>
            <button type="button" className="btn btn-ghost profile-logout" onClick={handleLogout}>
              <LogOut size={15} /> 退出登录
            </button>
          </div>
          <div className="profile-quick">
            <Link to="/settings/skills" className="quick-link">
              <span className="quick-icon green">
                <BookOpen size={18} />
              </span>
              <span>
                <strong>技能库</strong>
                <em>上传并管理 SKILL.md / zip 技能</em>
              </span>
            </Link>
            <Link to="/settings/mcp" className="quick-link">
              <span className="quick-icon blue">
                <Plug size={18} />
              </span>
              <span>
                <strong>MCP 服务</strong>
                <em>添加远程 MCP、凭据并测试连接</em>
              </span>
            </Link>
          </div>
        </section>

        <section className="account-card usage-card">
          <div className="account-card-head">
            <h2>
              <UserRound size={17} /> 我的用量
            </h2>
            <span className="section-hint">实时统计自 MySQL 元数据</span>
          </div>
          <div className="usage-grid">
            {stats.map((s) => {
              const Icon = s.icon
              return (
                <div key={s.label} className="usage-tile">
                  <span className="usage-icon">
                    <Icon size={17} />
                  </span>
                  <div>
                    <div className="usage-value">{s.value}</div>
                    <div className="usage-label">{s.label}</div>
                    <div className="usage-hint">{s.hint}</div>
                  </div>
                </div>
              )
            })}
          </div>
        </section>

        <section className="account-card deploy-card">
          <div className="account-card-head">
            <h2>
              <CloudCog size={17} /> 当前部署
            </h2>
            {capabilities && <span className="tag tag-green">v{capabilities.version}</span>}
          </div>
          <div className="deploy-rows">
            <div className="deploy-row">
              <span>默认模型</span>
              <strong>
                <Sparkles size={14} /> {capabilities?.model || '—'}
              </strong>
            </div>
            <div className="deploy-row">
              <span>模型提供方</span>
              <strong>{capabilities?.llm_provider || '—'}</strong>
            </div>
            <div className="deploy-row">
              <span>单文件上传上限</span>
              <strong>{formatBytes(capabilities?.limits.max_upload_bytes || 0)}</strong>
            </div>
            <div className="deploy-row">
              <span>单对话文件与产物上限</span>
              <strong>{capabilities?.limits.max_session_artifacts ?? '—'} 个</strong>
            </div>
            <div className="deploy-row">
              <span>技能包大小上限</span>
              <strong>{formatBytes(capabilities?.limits.max_skill_bytes || 0)}</strong>
            </div>
          </div>
          <div className="deploy-features">
            <span className="feature-pill ok">
              <CheckCircle2 size={14} /> 多轮对话与流式输出
            </span>
            <span className="feature-pill ok">
              <CheckCircle2 size={14} /> 文件上传与产物归档
            </span>
            <span className="feature-pill ok">
              <CheckCircle2 size={14} /> 技能上传与按会话启用
            </span>
            <span className={capabilities?.features.mcp_http ? 'feature-pill ok' : 'feature-pill off'}>
              {capabilities?.features.mcp_http ? <CheckCircle2 size={14} /> : <XCircle size={14} />} HTTP MCP
            </span>
            <span className={capabilities?.features.mcp_stdio ? 'feature-pill ok' : 'feature-pill off'}>
              {capabilities?.features.mcp_stdio ? <CheckCircle2 size={14} /> : <XCircle size={14} />} stdio MCP
            </span>
            <span className="feature-pill ok">
              <CheckCircle2 size={14} /> 工具审批与提问
            </span>
          </div>
        </section>

        <section className="account-card arch-card">
          <div className="account-card-head">
            <h2>
              <ShieldCheck size={17} /> 多实例可靠性
            </h2>
          </div>
          <p className="arch-text">
            控制面与前端均为无状态副本，可部署在任意随机路由的负载均衡之后。会话归属与沙箱绑定保存在 MySQL，会话级互斥锁与路由缓存使用
            Redis Cluster（Hash Tag <code>{'{sessionId}'}</code>），文件与产物通过腾讯 COS API 持久化，因此任意副本都能处理任意请求与断线重连的 SSE。
          </p>
          <div className="arch-badges">
            <span>
              <Database size={14} /> MySQL 元数据与消息镜像
            </span>
            <span>
              <ShieldCheck size={14} /> Redis Cluster 分布式锁
            </span>
            <span>
              <HardDrive size={14} /> COS 签名直连对象存储
            </span>
          </div>
        </section>
      </div>
    </div>
  )
}
