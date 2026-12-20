import { NavLink } from 'react-router-dom'
import { BadgeCheck, BookOpen, Cloud, Plug, UserRound } from 'lucide-react'
import { cx, fileKind, fileTone, type FileKind } from '../utils'
import { FileArchive, FileCode2, FileImage, FileSpreadsheet, FileText, FileType2, File as FileGeneric } from 'lucide-react'

export function Switch({
  checked,
  onChange,
  disabled,
  label,
}: {
  checked: boolean
  onChange: (checked: boolean) => void
  disabled?: boolean
  label?: string
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label || '切换'}
      disabled={disabled}
      className={cx('switch', checked && 'switch-on')}
      onClick={() => onChange(!checked)}
    >
      <span className="switch-thumb" />
    </button>
  )
}

export function SettingsTabs() {
  const tabs = [
    { to: '/settings/skills', label: '技能 Skills', icon: BookOpen },
    { to: '/settings/mcp', label: 'MCP 服务', icon: Plug },
    { to: '/settings/account', label: '账号与用量', icon: UserRound },
  ]
  return (
    <div className="settings-tabs">
      {tabs.map((tab) => {
        const Icon = tab.icon
        return (
          <NavLink key={tab.to} to={tab.to} className={({ isActive }) => cx('settings-tab', isActive && 'settings-tab-active')}>
            <Icon size={16} />
            {tab.label}
          </NavLink>
        )
      })}
    </div>
  )
}

export function PageHeading({ title, description, actions }: { title: string; description: string; actions?: React.ReactNode }) {
  return (
    <div className="page-heading">
      <div>
        <h1>{title}</h1>
        <p>{description}</p>
      </div>
      {actions && <div className="page-heading-actions">{actions}</div>}
    </div>
  )
}

export function FileTypeIcon({ name, contentType, size = 'md' }: { name: string; contentType: string; size?: 'sm' | 'md' | 'lg' }) {
  const kind = fileKind(contentType, name)
  const tone = fileTone(kind)
  const Icon = iconFor(kind)
  return (
    <span className={cx('file-type-icon', `tone-${tone}`, `file-type-${size}`)}>
      <Icon size={size === 'lg' ? 22 : size === 'sm' ? 14 : 17} />
    </span>
  )
}

function iconFor(kind: FileKind) {
  switch (kind) {
    case 'image':
      return FileImage
    case 'pdf':
      return FileType2
    case 'table':
      return FileSpreadsheet
    case 'code':
      return FileCode2
    case 'archive':
      return FileArchive
    case 'markdown':
    case 'text':
      return FileText
    default:
      return FileGeneric
  }
}

export function EmptyState({
  icon,
  title,
  description,
  action,
}: {
  icon?: React.ReactNode
  title: string
  description?: string
  action?: React.ReactNode
}) {
  return (
    <div className="empty-state">
      {icon && <div className="empty-icon">{icon}</div>}
      <h3>{title}</h3>
      {description && <p>{description}</p>}
      {action && <div className="empty-action">{action}</div>}
    </div>
  )
}

export function CloudBadge() {
  return (
    <span className="cloud-badge">
      <Cloud size={13} /> Mote Cloud
    </span>
  )
}

export function VerifiedBadge({ label = '已连接' }: { label?: string }) {
  return (
    <span className="verified-badge">
      <BadgeCheck size={14} /> {label}
    </span>
  )
}
