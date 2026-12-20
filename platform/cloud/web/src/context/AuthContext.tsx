import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react'
import { authApi, capabilitiesApi } from '../api'
import type { Capabilities, User, UserUsage } from '../types'

type AuthContextValue = {
  user: User | null
  usage: UserUsage | null
  capabilities: Capabilities | null
  loading: boolean
  login: (email: string, password: string) => Promise<void>
  register: (email: string, password: string, name: string) => Promise<void>
  logout: () => Promise<void>
  refreshMe: () => Promise<void>
}

const AuthContext = createContext<AuthContextValue | null>(null)

export function AuthProvider({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<User | null>(null)
  const [usage, setUsage] = useState<UserUsage | null>(null)
  const [capabilities, setCapabilities] = useState<Capabilities | null>(null)
  const [loading, setLoading] = useState(true)

  const refreshMe = useCallback(async () => {
    try {
      const me = await authApi.me()
      setUser(me.user)
      setUsage(me.usage)
    } catch {
      setUser(null)
      setUsage(null)
    }
  }, [])

  useEffect(() => {
    let cancelled = false
    const bootstrap = async () => {
      const capsPromise = capabilitiesApi.get().catch(() => null)
      const mePromise = authApi.me().catch(() => null)
      const [caps, me] = await Promise.all([capsPromise, mePromise])
      if (cancelled) return
      if (caps) setCapabilities(caps)
      if (me) {
        setUser(me.user)
        setUsage(me.usage)
      }
      setLoading(false)
    }
    bootstrap()
    const onUnauthorized = () => {
      setUser(null)
      setUsage(null)
    }
    window.addEventListener('mote:unauthorized', onUnauthorized)
    return () => {
      cancelled = true
      window.removeEventListener('mote:unauthorized', onUnauthorized)
    }
  }, [])

  const login = useCallback(async (email: string, password: string) => {
    const resp = await authApi.login(email, password)
    setUser(resp.user)
    try {
      const me = await authApi.me()
      setUsage(me.usage)
    } catch {
      /* usage is optional */
    }
  }, [])

  const register = useCallback(async (email: string, password: string, name: string) => {
    const resp = await authApi.register(email, password, name)
    setUser(resp.user)
    try {
      const me = await authApi.me()
      setUsage(me.usage)
    } catch {
      /* usage is optional */
    }
  }, [])

  const logout = useCallback(async () => {
    try {
      await authApi.logout()
    } catch {
      /* clear local state even if the request failed */
    }
    setUser(null)
    setUsage(null)
  }, [])

  const value = useMemo<AuthContextValue>(
    () => ({ user, usage, capabilities, loading, login, register, logout, refreshMe }),
    [user, usage, capabilities, loading, login, register, logout, refreshMe],
  )
  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>
}

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext)
  if (!ctx) throw new Error('useAuth must be used inside AuthProvider')
  return ctx
}
