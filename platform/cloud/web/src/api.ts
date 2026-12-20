import type {
  Capabilities,
  FileView,
  MCPListResponse,
  MCPTestResult,
  MCPView,
  MeResponse,
  PromptResponse,
  SessionDetail,
  SessionView,
  SkillsResponse,
  SkillView,
  User,
} from './types'

export class ApiError extends Error {
  status: number
  code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

type RequestOptions = {
  method?: string
  body?: unknown
  formData?: FormData
  rawBody?: BodyInit
  headers?: Record<string, string>
  skipAuthEvent?: boolean
}

export async function api<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json', ...(options.headers || {}) }
  let body: BodyInit | undefined
  if (options.formData) {
    body = options.formData
  } else if (options.rawBody !== undefined) {
    body = options.rawBody
  } else if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json'
    body = JSON.stringify(options.body)
  }
  let resp: Response
  try {
    resp = await fetch(path, { method: options.method || (body !== undefined ? 'POST' : 'GET'), headers, body, credentials: 'include' })
  } catch {
    throw new ApiError(0, 'network_error', '无法连接到服务器，请检查网络后重试')
  }
  if (resp.status === 204) return undefined as T
  const text = await resp.text()
  let data: unknown = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      data = null
    }
  }
  if (!resp.ok) {
    const payload = (data || {}) as { code?: string; error?: string }
    if (resp.status === 401 && !options.skipAuthEvent) {
      window.dispatchEvent(new CustomEvent('mote:unauthorized'))
    }
    throw new ApiError(resp.status, payload.code || 'request_failed', payload.error || `请求失败（${resp.status}）`)
  }
  return data as T
}

export const authApi = {
  me: () => api<MeResponse>('/api/auth/me', { skipAuthEvent: true }),
  login: (email: string, password: string) =>
    api<{ token: string; user: User }>('/api/auth/login', { body: { email, password }, skipAuthEvent: true }),
  register: (email: string, password: string, name: string) =>
    api<{ token: string; user: User }>('/api/auth/register', { body: { email, password, name }, skipAuthEvent: true }),
  logout: () => api<{ ok: boolean }>('/api/auth/logout', { method: 'POST', skipAuthEvent: true }),
}

export const capabilitiesApi = {
  get: () => api<Capabilities>('/api/capabilities', { skipAuthEvent: true }),
}

export const sessionsApi = {
  list: (q = '') => api<{ sessions: SessionView[] }>(`/api/sessions${q ? `?q=${encodeURIComponent(q)}` : ''}`),
  create: (payload: { title?: string; selected_skill_ids?: string[]; selected_mcp_ids?: string[] } = {}) =>
    api<SessionView>('/api/sessions', { body: payload }),
  get: (sid: string) => api<SessionDetail>(`/api/sessions/${sid}`),
  patch: (sid: string, payload: { title?: string; selected_skill_ids?: string[]; selected_mcp_ids?: string[] }) =>
    api<SessionView>(`/api/sessions/${sid}`, { method: 'PATCH', body: payload }),
  remove: (sid: string) => api<void>(`/api/sessions/${sid}`, { method: 'DELETE' }),
  prompt: (sid: string, content: string, fileIds: string[]) =>
    api<PromptResponse>(`/api/sessions/${sid}/prompt`, { body: { content, file_ids: fileIds } }),
  cancel: (sid: string) => api<{ cancelled: boolean }>(`/api/sessions/${sid}/cancel`, { method: 'POST', body: {} }),
  approval: (sid: string, id: string, approved: boolean, alwaysAllow = false) =>
    api<{ ok: boolean }>(`/api/sessions/${sid}/approvals/${id}`, { body: { approved, always_allow: alwaysAllow } }),
  ask: (sid: string, id: string, payload: Record<string, unknown>) =>
    api<{ ok: boolean }>(`/api/sessions/${sid}/asks/${id}`, { body: payload }),
  deleteFile: (sid: string, fid: string) => api<void>(`/api/sessions/${sid}/files/${fid}`, { method: 'DELETE' }),
}

export const skillsApi = {
  list: () => api<SkillsResponse>('/api/skills'),
  get: (id: string) => api<SkillView>(`/api/skills/${id}`),
  upload: (file: File, onProgress?: (percent: number) => void) => {
    const form = new FormData()
    form.append('file', file, file.name)
    onProgress?.(5)
    return api<SkillView>('/api/skills', { formData: form }).then((view) => {
      onProgress?.(100)
      return view
    })
  },
  setEnabled: (id: string, enabled: boolean) => api<SkillView>(`/api/skills/${id}`, { method: 'PATCH', body: { enabled } }),
  remove: (id: string) => api<void>(`/api/skills/${id}`, { method: 'DELETE' }),
}

export const mcpApi = {
  list: () => api<MCPListResponse>('/api/mcp'),
  create: (payload: Record<string, unknown>) => api<MCPView>('/api/mcp', { body: payload }),
  update: (id: string, payload: Record<string, unknown>) => api<MCPView>(`/api/mcp/${id}`, { method: 'PUT', body: payload }),
  remove: (id: string) => api<void>(`/api/mcp/${id}`, { method: 'DELETE' }),
  test: (id: string) => api<MCPTestResult>(`/api/mcp/${id}/test`, { method: 'POST', body: {} }),
}

export function uploadWithProgress<T>(url: string, file: File, onProgress?: (percent: number) => void): Promise<T> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    xhr.open('POST', url)
    xhr.withCredentials = true
    xhr.setRequestHeader('Content-Type', 'application/octet-stream')
    xhr.upload.onprogress = (ev) => {
      if (ev.lengthComputable && onProgress) onProgress(Math.round((ev.loaded / ev.total) * 100))
    }
    xhr.onerror = () => reject(new ApiError(0, 'network_error', '上传失败，请检查网络'))
    xhr.onload = () => {
      let data: unknown = null
      try {
        data = xhr.responseText ? JSON.parse(xhr.responseText) : null
      } catch {
        data = null
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        resolve(data as T)
        return
      }
      const payload = (data || {}) as { code?: string; error?: string }
      if (xhr.status === 401) window.dispatchEvent(new CustomEvent('mote:unauthorized'))
      reject(new ApiError(xhr.status, payload.code || 'upload_failed', payload.error || '上传失败'))
    }
    xhr.send(file)
  })
}

export function uploadSessionFile(
  sid: string,
  file: File,
  onProgress?: (percent: number) => void,
): Promise<FileView> {
  return uploadWithProgress<FileView>(`/api/sessions/${sid}/files?name=${encodeURIComponent(file.name)}`, file, onProgress)
}

export function fileContentUrl(sid: string, fid: string, inline = true, preview = false): string {
  const params = new URLSearchParams()
  if (inline) params.set('inline', '1')
  if (preview) params.set('preview', '1')
  const q = params.toString()
  return `/api/sessions/${sid}/files/${fid}/content${q ? `?${q}` : ''}`
}

export function fileDownloadUrl(sid: string, fid: string): string {
  return `/api/sessions/${sid}/files/${fid}/download`
}
