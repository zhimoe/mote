export interface User {
  id: string
  email: string
  name: string
  created_at: string
}

export interface UserUsage {
  sessions: number
  files: number
  storage_bytes: number
  skills: number
  mcp_servers: number
}

export interface SessionView {
  id: string
  title: string
  preview: string
  selected_skill_ids: string[]
  selected_mcp_ids: string[]
  model: string
  status: string
  active_turn_id?: string
  created_at: string
  updated_at: string
  last_message_at?: string
}

export interface ToolCall {
  id: string
  name: string
  arguments?: Record<string, unknown>
  raw_args?: string
}

export interface ToolResult {
  tool_call_id: string
  name: string
  content: string
  is_error?: boolean
  status?: string
  exit_code?: number
  timed_out?: boolean
  duration_ms?: number
}

export interface StoredMessage {
  id: string
  role: 'user' | 'assistant' | 'tool' | 'system' | string
  content?: string
  thinking?: string
  kind?: string
  tool_calls?: ToolCall[]
  tool_result?: ToolResult
  metadata?: Record<string, unknown>
  created_at: string
}

export interface FileView {
  id: string
  name: string
  kind: 'input' | 'output' | string
  content_type: string
  size: number
  sha256: string
  status: string
  worker_path?: string
  worker_artifact_id?: string
  created_at: string
}

export interface RuntimeSkill {
  id?: string
  slug?: string
  name: string
  description?: string
  source?: string
  builtin?: boolean
}

export interface RuntimeMCP {
  slug: string
  name: string
  connected: boolean
  tool_count: number
  error?: string
  status?: string
}

export interface SessionRuntime {
  model: string
  skills: RuntimeSkill[]
  mcp: RuntimeMCP[]
}

export interface SessionState {
  online: boolean
  busy: boolean
  active_turn_id?: string
  last_seq: number
  draft?: string
  provider?: string
  model?: string
  pending_approvals: Record<string, unknown>[]
  pending_asks: Record<string, unknown>[]
}

export interface SessionDetail {
  session: SessionView
  messages: StoredMessage[]
  files: FileView[]
  state: SessionState
  runtime: SessionRuntime
}

export interface Capabilities {
  app_name: string
  version: string
  model: string
  llm_provider: string
  demo_mcp_url?: string
  features: {
    mcp_http: boolean
    mcp_stdio: boolean
    skills_upload: boolean
    approvals: boolean
  }
  limits: {
    max_upload_bytes: number
    max_session_artifacts: number
    max_skill_bytes: number
  }
}

export interface SkillFileView {
  path: string
  size: number
  content?: string
}

export interface SkillView {
  id: string
  slug: string
  name: string
  description: string
  enabled: boolean
  builtin: boolean
  version: number
  file_count: number
  size_bytes: number
  created_at: string
  updated_at: string
  skill_md?: string
  files?: SkillFileView[]
}

export interface SkillsResponse {
  skills: SkillView[]
  builtin: RuntimeSkill[]
}

export interface MCPView {
  id: string
  slug: string
  name: string
  transport: string
  url?: string
  command?: string
  args: string[]
  header_keys: string[]
  env_keys: string[]
  enabled: boolean
  require_confirmation: boolean
  timeout_sec: number
  last_status?: string
  last_error?: string
  last_tool_count: number
  last_tested_at?: string
  created_at: string
  updated_at: string
}

export interface MCPListResponse {
  servers: MCPView[]
  stdio_enabled: boolean
}

export interface MCPTool {
  name: string
  description?: string
}

export interface MCPTestResult {
  ok: boolean
  tools: MCPTool[]
  error?: string
  latency_ms: number
}

export interface PromptResponse {
  turn_id: string
  cursor: number
  session: SessionView
}

export interface MeResponse {
  user: User
  usage: UserUsage
  instance: string
}

export type MoteEvent = {
  seq?: number
  id?: string
  session_id?: string
  turn_id?: string
  timestamp?: string
  type: string
  payload?: Record<string, unknown>
}

export const MOTE_EVENT_TYPES = [
  'turn_start',
  'text_delta',
  'thinking_delta',
  'tool_output_delta',
  'tool_call_start',
  'tool_call_progress',
  'tool_call_result',
  'approval_required',
  'approval_resolved',
  'ask_required',
  'ask_resolved',
  'plan_updated',
  'compaction',
  'subagent_update',
  'steer_injected',
  'queue_update',
  'usage',
  'audit',
  'notice',
  'error',
  'done',
  'resync_required',
] as const
