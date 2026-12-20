import { Navigate, Outlet, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { Menu } from 'lucide-react'
import AuthPage from './pages/AuthPage'
import { ChatRoute } from './pages/ChatPage'
import SkillsPage from './pages/SkillsPage'
import McpPage from './pages/McpPage'
import AccountPage from './pages/AccountPage'
import { Sidebar } from './components/Sidebar'
import { BrandMark } from './components/Brand'
import { useAuth } from './context/AuthContext'
import { WorkspaceProvider, useWorkspace } from './context/WorkspaceContext'

function Splash() {
  return (
    <div className="splash">
      <BrandMark size={46} />
      <span className="splash-text">正在进入 Mote Cloud…</span>
    </div>
  )
}

function AppShell() {
  const { setSidebarOpen } = useWorkspace()
  const navigate = useNavigate()
  return (
    <div className="app-shell">
      <Sidebar />
      <main className="app-main">
        <button type="button" className="icon-btn mobile-settings-menu" onClick={() => setSidebarOpen(true)} aria-label="打开菜单">
          <Menu size={19} />
        </button>
        <button type="button" className="mobile-settings-brand" onClick={() => navigate('/')}>
          <BrandMark size={26} /> Mote Cloud
        </button>
        <Outlet />
      </main>
    </div>
  )
}

function ProtectedLayout() {
  const { user, loading } = useAuth()
  const location = useLocation()
  if (loading) return <Splash />
  if (!user) return <Navigate to="/login" replace state={{ from: location.pathname + location.search }} />
  return (
    <WorkspaceProvider>
      <AppShell />
    </WorkspaceProvider>
  )
}

export default function App() {
  return (
    <Routes>
      <Route path="/login" element={<AuthPage mode="login" />} />
      <Route path="/register" element={<AuthPage mode="register" />} />
      <Route element={<ProtectedLayout />}>
        <Route path="/" element={<ChatRoute />} />
        <Route path="/c/:sessionId" element={<ChatRoute />} />
        <Route path="/settings" element={<Navigate to="/settings/skills" replace />} />
        <Route path="/settings/skills" element={<SkillsPage />} />
        <Route path="/settings/mcp" element={<McpPage />} />
        <Route path="/settings/account" element={<AccountPage />} />
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  )
}
