import { useMemo, useState } from 'react'
import { NavLink, useLocation, useNavigate } from 'react-router-dom'
import { BookOpen, LogOut, MessageSquare, Plug, Plus, Search, Trash2, UserRound, X } from 'lucide-react'
import { BrandMark } from './Brand'
import { Modal } from './Modal'
import { useAuth } from '../context/AuthContext'
import { useWorkspace } from '../context/WorkspaceContext'
import { useToast } from '../context/ToastContext'
import { sessionsApi } from '../api'
import type { SessionView } from '../types'
import { cx, groupSessions, initialOf } from '../utils'

export function Sidebar() {
  const { user, logout } = useAuth()
  const { sessions, sessionsLoading, sidebarOpen, setSidebarOpen, removeSessionLocal, refreshSessions } = useWorkspace()
  const { toast } = useToast()
  const navigate = useNavigate()
  const location = useLocation()
  const [query, setQuery] = useState('')
  const [deleting, setDeleting] = useState<SessionView | null>(null)
  const [deleteBusy, setDeleteBusy] = useState(false)

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return sessions
    return sessions.filter((s) => s.title.toLowerCase().includes(q) || s.preview.toLowerCase().includes(q))
  }, [sessions, query])
  const groups = useMemo(() => groupSessions(filtered), [filtered])

  const go = (path: string) => {
    navigate(path)
    setSidebarOpen(false)
  }

  const confirmDelete = async () => {
    if (!deleting) return
    setDeleteBusy(true)
    try {
      await sessionsApi.remove(deleting.id)
      removeSessionLocal(deleting.id)
      if (location.pathname === `/c/${deleting.id}`) navigate('/')
      toast('对话已删除', 'success')
      setDeleting(null)
    } catch (err) {
      toast(err instanceof Error ? err.message : '删除失败', 'error')
      refreshSessions()
    } finally {
      setDeleteBusy(false)
    }
  }

  const handleLogout = async () => {
    await logout()
    navigate('/login', { replace: true })
  }

  return (
    <>
      <div className={cx('sidebar-backdrop', sidebarOpen && 'show')} onClick={() => setSidebarOpen(false)} />
      <aside className={cx('sidebar', sidebarOpen && 'sidebar-open')}>
        <div className="sidebar-top">
          <button type="button" className="brand-row" onClick={() => go('/')} aria-label="Mote Cloud 首页">
            <span className="brand-mark-wrap">
              <BrandMark size={36} />
            </span>
            <span className="brand-text">
              <span className="brand-name">Mote Cloud</span>
              <span className="brand-sub">Agent Workspace</span>
            </span>
          </button>
          <button type="button" className="sidebar-close" onClick={() => setSidebarOpen(false)} aria-label="收起侧栏">
            <X size={18} />
          </button>
        </div>

        <button type="button" className="new-chat-btn" onClick={() => go('/')}>
          <Plus size={17} strokeWidth={2.4} />
          <span>新建对话</span>
        </button>

        <div className="sidebar-search">
          <Search size={15} />
          <input value={query} onChange={(e) => setQuery(e.target.value)} placeholder="搜索对话" aria-label="搜索对话" />
          {query && (
            <button type="button" onClick={() => setQuery('')} aria-label="清除搜索">
              <X size={13} />
            </button>
          )}
        </div>

        <div className="session-scroll">
          {sessionsLoading && sessions.length === 0 && (
            <div className="session-skeletons">
              {[0, 1, 2, 3].map((i) => (
                <div key={i} className="session-skeleton" />
              ))}
            </div>
          )}
          {!sessionsLoading && filtered.length === 0 && (
            <div className="session-empty">
              <MessageSquare size={18} />
              <span>{query ? '没有匹配的对话' : '还没有对话，开始第一段任务吧'}</span>
            </div>
          )}
          {groups.map((group) => (
            <div key={group.label} className="session-group">
              <div className="session-group-label">{group.label}</div>
              {group.items.map((session) => {
                const active = location.pathname === `/c/${session.id}`
                return (
                  <div key={session.id} className={cx('session-item-wrap', active && 'active')}>
                    <button type="button" className="session-item" onClick={() => go(`/c/${session.id}`)} title={session.title}>
                      <span className="session-item-title">{session.title || '新对话'}</span>
                      {session.preview && <span className="session-item-preview">{session.preview}</span>}
                    </button>
                    <button
                      type="button"
                      className="session-delete"
                      aria-label={`删除对话 ${session.title}`}
                      onClick={(e) => {
                        e.stopPropagation()
                        setDeleting(session)
                      }}
                    >
                      <Trash2 size={14} />
                    </button>
                  </div>
                )
              })}
            </div>
          ))}
        </div>

        <div className="sidebar-nav">
          <NavLink to="/settings/skills" className={({ isActive }) => cx('sidebar-link', isActive && 'active')} onClick={() => setSidebarOpen(false)}>
            <BookOpen size={17} />
            <span>技能库</span>
          </NavLink>
          <NavLink to="/settings/mcp" className={({ isActive }) => cx('sidebar-link', isActive && 'active')} onClick={() => setSidebarOpen(false)}>
            <Plug size={17} />
            <span>MCP 服务</span>
          </NavLink>
          <NavLink to="/settings/account" className={({ isActive }) => cx('sidebar-link', isActive && 'active')} onClick={() => setSidebarOpen(false)}>
            <UserRound size={17} />
            <span>个人中心</span>
          </NavLink>
        </div>

        <div className="sidebar-user">
          <button type="button" className="user-chip" onClick={() => go('/settings/account')}>
            <span className="avatar avatar-sm">{initialOf(user?.name || '', user?.email || '')}</span>
            <span className="user-chip-text">
              <span className="user-chip-name">{user?.name || '未设置昵称'}</span>
              <span className="user-chip-email">{user?.email}</span>
            </span>
          </button>
          <button type="button" className="sidebar-icon-btn" onClick={handleLogout} aria-label="退出登录" title="退出登录">
            <LogOut size={16} />
          </button>
        </div>
      </aside>

      <Modal
        open={!!deleting}
        onClose={() => !deleteBusy && setDeleting(null)}
        title="删除对话"
        size="sm"
        footer={
          <>
            <button type="button" className="btn btn-ghost" onClick={() => setDeleting(null)} disabled={deleteBusy}>
              取消
            </button>
            <button type="button" className="btn btn-danger" onClick={confirmDelete} disabled={deleteBusy}>
              {deleteBusy ? '删除中…' : '删除'}
            </button>
          </>
        }
      >
        <p className="confirm-text">
          确定删除「<strong>{deleting?.title || '新对话'}</strong>」吗？该对话的消息、沙箱工作区与已归档的产物都会被永久清理，无法恢复。
        </p>
      </Modal>
    </>
  )
}
