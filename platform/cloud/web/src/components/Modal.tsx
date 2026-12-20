import { useEffect, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { X } from 'lucide-react'
import { cx } from '../utils'

type ModalProps = {
  open: boolean
  onClose: () => void
  title?: ReactNode
  subtitle?: ReactNode
  children: ReactNode
  footer?: ReactNode
  size?: 'sm' | 'md' | 'lg' | 'xl'
  variant?: 'center' | 'drawer'
  headerExtra?: ReactNode
}

export function Modal({ open, onClose, title, subtitle, children, footer, size = 'md', variant = 'center', headerExtra }: ModalProps) {
  useEffect(() => {
    if (!open) return
    const onKey = (ev: KeyboardEvent) => {
      if (ev.key === 'Escape') onClose()
    }
    document.addEventListener('keydown', onKey)
    const prev = document.body.style.overflow
    document.body.style.overflow = 'hidden'
    return () => {
      document.removeEventListener('keydown', onKey)
      document.body.style.overflow = prev
    }
  }, [open, onClose])

  if (!open) return null
  return createPortal(
    <div className={cx('modal-overlay', variant === 'drawer' && 'modal-overlay-drawer')} onMouseDown={(ev) => ev.target === ev.currentTarget && onClose()}>
      <div className={cx('modal-panel', `modal-${size}`, variant === 'drawer' && 'modal-drawer-panel')} role="dialog" aria-modal="true">
        {(title || subtitle || headerExtra) && (
          <div className="modal-header">
            <div className="modal-title-wrap">
              <div className="modal-title">{title}</div>
              {subtitle && <div className="modal-subtitle">{subtitle}</div>}
            </div>
            <div className="modal-header-right">
              {headerExtra}
              <button type="button" className="icon-btn" onClick={onClose} aria-label="关闭">
                <X size={18} />
              </button>
            </div>
          </div>
        )}
        <div className="modal-body">{children}</div>
        {footer && <div className="modal-footer">{footer}</div>}
      </div>
    </div>,
    document.body,
  )
}
