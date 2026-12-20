import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react'
import { sessionsApi } from '../api'
import type { SessionView } from '../types'
import { sessionActivity } from '../utils'

type WorkspaceContextValue = {
  sessions: SessionView[]
  sessionsLoading: boolean
  refreshSessions: () => Promise<void>
  upsertSession: (session: SessionView) => void
  removeSessionLocal: (id: string) => void
  sidebarOpen: boolean
  setSidebarOpen: (open: boolean) => void
}

const WorkspaceContext = createContext<WorkspaceContextValue | null>(null)

function sortSessions(list: SessionView[]): SessionView[] {
  return [...list].sort((a, b) => sessionActivity(b).getTime() - sessionActivity(a).getTime())
}

export function WorkspaceProvider({ children }: { children: ReactNode }) {
  const [sessions, setSessions] = useState<SessionView[]>([])
  const [sessionsLoading, setSessionsLoading] = useState(true)
  const [sidebarOpen, setSidebarOpen] = useState(false)

  const refreshSessions = useCallback(async () => {
    try {
      const data = await sessionsApi.list()
      setSessions(sortSessions(data.sessions || []))
    } catch {
      /* sidebar refresh errors are non-fatal */
    } finally {
      setSessionsLoading(false)
    }
  }, [])

  const upsertSession = useCallback((session: SessionView) => {
    setSessions((prev) => {
      const rest = prev.filter((item) => item.id !== session.id)
      return sortSessions([session, ...rest])
    })
  }, [])

  const removeSessionLocal = useCallback((id: string) => {
    setSessions((prev) => prev.filter((item) => item.id !== id))
  }, [])

  useEffect(() => {
    refreshSessions()
  }, [refreshSessions])

  const value = useMemo<WorkspaceContextValue>(
    () => ({ sessions, sessionsLoading, refreshSessions, upsertSession, removeSessionLocal, sidebarOpen, setSidebarOpen }),
    [sessions, sessionsLoading, refreshSessions, upsertSession, removeSessionLocal, sidebarOpen],
  )
  return <WorkspaceContext.Provider value={value}>{children}</WorkspaceContext.Provider>
}

export function useWorkspace(): WorkspaceContextValue {
  const ctx = useContext(WorkspaceContext)
  if (!ctx) throw new Error('useWorkspace must be used inside WorkspaceProvider')
  return ctx
}
