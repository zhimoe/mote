// Wire types shared by the Mote HTTP/SSE, gateway, and JSON-RPC transports.
// Shapes mirror internal/protocol/protocol.go and the HTTP API contracts.

export type Role = "system" | "user" | "assistant" | "tool";
export type RiskLevel = "read" | "write" | "exec";
export type ToolStatus = "ok" | "started" | "denied" | "error" | "timeout" | "exit_error";
export type RunStatus = "queued" | "running" | "finished" | "interrupted";
export type StopReason =
  | "end_turn"
  | "stop"
  | "stop_sequence"
  | "length"
  | "max_tokens"
  | "tool_use"
  | "tool_calls"
  | "function_call"
  | "content_filter"
  | "refusal"
  | "pause_turn"
  | "model_context_window_exceeded"
  | "cancelled"
  | "cost_limit"
  | "loop_detected"
  | "max_turns"
  | "error"
  | "lease_expired"
  | "other";

export interface JsonObject {
  [key: string]: unknown;
}

// ---------------------------------------------------------------------------
// Streaming events
// ---------------------------------------------------------------------------

export type MoteEventType =
  | "turn_start"
  | "text_delta"
  | "thinking_delta"
  | "tool_output_delta"
  | "tool_call_start"
  | "tool_call_progress"
  | "tool_call_result"
  | "approval_required"
  | "approval_resolved"
  | "ask_required"
  | "ask_resolved"
  | "plan_updated"
  | "compaction"
  | "subagent_update"
  | "steer_injected"
  | "queue_update"
  | "usage"
  | "audit"
  | "notice"
  | "error"
  | "done"
  | (string & {});

export interface TurnStartPayload {
  provider?: string;
  model?: string;
}

export interface TextDeltaPayload {
  text: string;
}

export interface ThinkingDeltaPayload {
  text: string;
}

export interface ToolOutputDeltaPayload {
  call_id: string;
  stream: string;
  text: string;
}

export interface ToolCallStartPayload {
  call_id: string;
  tool_name: string;
  risk_level?: RiskLevel;
  args?: JsonObject;
}

export interface ToolCallResultPayload {
  call_id: string;
  tool_name: string;
  status?: ToolStatus;
  is_error?: boolean;
  content?: string;
  duration_ms?: number;
  spill_path?: string;
  exit_code?: number | null;
  timed_out?: boolean;
}

export interface ApprovalRequiredPayload {
  approval_id: string;
  session_id?: string;
  turn_id?: string;
  tool_name: string;
  risk_level: RiskLevel;
  summary: string;
  diff?: string;
  args?: JsonObject;
}

export interface ApprovalResolvedPayload {
  approval_id: string;
  approved: boolean;
  always?: boolean;
}

export interface AskOption {
  label: string;
  description?: string;
}

export interface AskQuestion {
  id?: string;
  header?: string;
  question: string;
  options?: AskOption[];
  multiple?: boolean;
  allow_other?: boolean;
}

export interface AskRequiredPayload {
  ask_id: string;
  session_id?: string;
  turn_id?: string;
  question?: string;
  options?: string[];
  multiple?: boolean;
  allow_other?: boolean;
  questions?: AskQuestion[];
}

export interface AskResolvedPayload {
  ask_id: string;
  cancelled?: boolean;
}

export interface PlanItem {
  id: string;
  title: string;
  status: "pending" | "in_progress" | "completed" | "failed" | "skipped" | (string & {});
}

export interface PlanUpdatedPayload {
  items: PlanItem[];
}

export interface SteerInjectedPayload {
  text: string;
}

export interface QueueUpdatePayload {
  steering?: QueuedPrompt[];
  followup?: QueuedPrompt[];
  pending?: number;
  [key: string]: unknown;
}

export interface UsagePayload {
  input_tokens?: number;
  output_tokens?: number;
  cost_usd?: number;
  total_cost?: number;
  [key: string]: unknown;
}

export interface ErrorPayload {
  error: string;
  operation?: string;
  session_id?: string;
  turn_id?: string;
}

export interface NoticePayload {
  message?: string;
  kind?: string;
  status?: string;
  success?: boolean;
}

export interface DonePayload {
  stop_reason?: StopReason;
  steps?: number;
  duration_ms?: number;
  usage?: Usage;
  trace_persisted?: boolean;
}

export interface MoteEvent<P = Record<string, unknown>> {
  seq?: number;
  id?: string;
  session_id: string;
  turn_id?: string;
  timestamp: string;
  type: MoteEventType;
  payload?: P;
}

// ---------------------------------------------------------------------------
// Sessions, messages, traces
// ---------------------------------------------------------------------------

export interface ImageAttachment {
  mime_type: string;
  /** Base64-encoded image bytes. */
  data: string;
  path?: string;
}

export interface ToolCall {
  id: string;
  name: string;
  arguments?: JsonObject;
  raw_args?: string;
}

export interface ToolResult {
  tool_call_id: string;
  name: string;
  content: string;
  status?: ToolStatus;
  is_error?: boolean;
  tainted?: boolean;
  spill_path?: string;
  duration_ms?: number;
  exit_code?: number | null;
  timed_out?: boolean;
  images?: ImageAttachment[];
}

export interface Message {
  id: string;
  parent_id?: string;
  session_id: string;
  role: Role;
  content?: string;
  thinking?: string;
  images?: ImageAttachment[];
  tool_calls?: ToolCall[];
  tool_result?: ToolResult;
  kind?: string;
  metadata?: JsonObject;
  created_at: string;
}

export interface Usage {
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  reasoning_tokens?: number;
  cost_usd?: number;
}

export interface SessionSettings {
  thinking_level?: string;
  disabled_tools?: string[];
  plan_active?: boolean;
  plan_prev_mode?: string;
  plan_draft?: string;
  plan_items?: PlanItem[];
  agent_allowed_tools?: string[];
  agent_mode?: string;
  agent_read_only?: boolean;
  agent_depth?: number;
  agent_isolated?: boolean;
  [key: string]: unknown;
}

export interface Session {
  id: string;
  title: string;
  workspace: string;
  provider: string;
  model: string;
  head_event_id?: string;
  parent_session?: string;
  agent_profile?: string;
  permission_mode?: string;
  settings?: SessionSettings;
  created_at: string;
  updated_at: string;
}

export interface ToolTrace {
  call_id: string;
  tool_name: string;
  risk_level: RiskLevel;
  args?: JsonObject;
  duration_ms: number;
  status: ToolStatus;
  error?: string;
  exit_code?: number | null;
  timed_out?: boolean;
}

export interface TurnTrace {
  turn_id: string;
  session_id: string;
  provider: string;
  model: string;
  user_input: string;
  steps: number;
  usage: Usage;
  tools?: ToolTrace[];
  stop_reason: StopReason;
  error?: string;
  started_at: string;
  finished_at: string;
  duration_ms: number;
}

export interface TurnRun {
  turn_id: string;
  session_id: string;
  status: RunStatus;
  stop_reason?: StopReason;
  created_at: string;
  finished_at?: string;
}

export interface QueuedPrompt {
  id: string;
  session_id: string;
  kind: "steer" | "followup" | (string & {});
  text: string;
  images?: ImageAttachment[];
  created_at?: string;
}

export interface SearchHit {
  session_id: string;
  message_id: string;
  snippet: string;
  created_at: string;
}

export interface FileSnapshot {
  id: string;
  session_id: string;
  message_id: string;
  path: string;
  before_mode?: number;
  pending?: boolean;
  before_hash?: string;
  before_exist: boolean;
  after_hash?: string;
  after_exist: boolean;
  created_at: string;
}

export interface FileDiff {
  snapshot_id: string;
  message_id: string;
  path: string;
  status: "added" | "modified" | "deleted" | (string & {});
  binary?: boolean;
  truncated?: boolean;
  additions?: number;
  deletions?: number;
  patch?: string;
}

export interface SessionDiff {
  session_id: string;
  files: FileDiff[];
}

export interface RewindFilePreview {
  path: string;
  action: "restore" | "delete" | "unchanged" | (string & {});
  conflict?: boolean;
  reason?: string;
}

export interface RewindPreview {
  session_id: string;
  target_message_id: string;
  can_rewind: boolean;
  reason?: string;
  files: RewindFilePreview[];
  note?: string;
}

// ---------------------------------------------------------------------------
// Interactions
// ---------------------------------------------------------------------------

export interface ApprovalDecision {
  approved: boolean;
  always_allow?: boolean;
  reason?: string;
}

export interface ApprovalRequest {
  approval_id: string;
  session_id?: string;
  turn_id?: string;
  tool_name: string;
  risk_level: RiskLevel;
  summary: string;
  diff?: string;
  args?: JsonObject;
}

export interface AskAnswer {
  id: string;
  selected?: string[];
  custom_text?: string;
  cancelled?: boolean;
}

export interface AskRequest {
  ask_id: string;
  session_id?: string;
  turn_id?: string;
  question?: string;
  options?: string[];
  multiple?: boolean;
  allow_other?: boolean;
  questions?: AskQuestion[];
}

export interface AskResponse {
  answer?: string;
  answers?: AskAnswer[];
  cancelled?: boolean;
}

// ---------------------------------------------------------------------------
// Host/runtime reports
// ---------------------------------------------------------------------------

export interface SandboxStatus {
  warning?: string;
  os?: string;
  backend?: string;
  available?: boolean;
  mode?: string;
  [key: string]: unknown;
}

export interface CapabilitiesLimits {
  max_images: number;
  max_upload_bytes: number;
  max_session_artifacts: number;
  max_file_bytes: number;
  event_ring_size: number;
  event_persist_limit: number;
}

export interface Capabilities {
  protocol_version: number;
  name: string;
  version: string;
  workspace: string;
  trusted_workspace: boolean;
  provider: string;
  model: string;
  thinking_level?: string;
  approval_mode: string;
  sandbox: SandboxStatus;
  features: string[];
  limits: CapabilitiesLimits;
}

export interface ModelInfo {
  id: string;
  context_window?: number;
  thinking_levels?: string[];
  prices_per_million?: JsonObject;
  capabilities?: JsonObject;
}

export interface ProviderCatalogItem {
  id: string;
  display_name?: string;
  kind: string;
  base_url?: string;
  configured: boolean;
  keyless?: boolean;
  default_model?: string;
  models: ModelInfo[];
}

export interface ModelsReport {
  active: {
    provider: string;
    model: string;
    thinking_level?: string;
  };
  providers: ProviderCatalogItem[];
}

export interface SkillInfo {
  name: string;
  description?: string;
  [key: string]: unknown;
}

export interface MCPServerStatus {
  name?: string;
  transport?: string;
  connected?: boolean;
  tool_count?: number;
  resource_count?: number;
  prompt_count?: number;
  oauth?: boolean;
  auth_required?: boolean;
  error?: string;
  [key: string]: unknown;
}

export interface PluginInfo {
  name?: string;
  path?: string;
  tools?: string[];
  hooks?: string[];
  commands?: string[];
  error?: string;
  [key: string]: unknown;
}

export interface DoctorReport {
  workspace: string;
  trusted_workspace: boolean;
  provider: string;
  model: string;
  api_key_configured: boolean;
  approval_mode: string;
  sandbox: SandboxStatus;
  browser_available: boolean;
  browser_path?: string;
  file_limits: JsonObject;
  files_enabled: boolean;
  active_tools: number;
  deferred_tools: number;
  skills_count: number;
  plugins?: PluginInfo[];
  mcp_servers?: MCPServerStatus[];
}

export interface AuditEvent {
  id: string;
  timestamp: string;
  session_id?: string;
  turn_id?: string;
  category: string;
  action: string;
  outcome: string;
  risk_level?: string;
  actor?: string;
  target?: string;
  details?: JsonObject;
  sandbox_mode?: string;
}

export interface SessionState {
  session_id?: string;
  busy: boolean;
  active_turn_id?: string;
  last_seq: number;
  draft?: string;
  provider?: string;
  model?: string;
  thinking_level?: string;
  mode?: string;
  pending_queue_count?: number;
  steering?: QueuedPrompt[];
  followup?: QueuedPrompt[];
  pending_approvals: MoteEvent<ApprovalRequiredPayload>[];
  pending_asks: MoteEvent<AskRequiredPayload>[];
  last_turn?: {
    turn_id: string;
    stop_reason: StopReason;
    finished_at: string;
    duration_ms: number;
  };
  latest_run?: TurnRun;
}

export interface MessageHistory {
  messages: Message[];
  last_seq: number;
  draft?: string;
}

export interface QueueState {
  revision?: number;
  steering: QueuedPrompt[];
  followup: QueuedPrompt[];
}

export interface PromptResponse {
  session_id: string;
  trace: TurnTrace;
}

export interface RunResponse {
  session_id: string;
  trace: TurnTrace;
  retry_of?: string;
}

export interface FileUpload {
  id: string;
  session_id: string;
  name: string;
  path: string;
  kind: "input" | "output" | (string & {});
  size: number;
  sha256: string;
  created_at: string;
}

export interface AgentReport {
  session: Session;
  messages: Message[];
}

// ---------------------------------------------------------------------------
// High-level turn result
// ---------------------------------------------------------------------------

export interface ToolCallRecord {
  callId: string;
  toolName: string;
  riskLevel?: RiskLevel;
  args?: JsonObject;
  status?: ToolStatus;
  content?: string;
  isError?: boolean;
  durationMs?: number;
  exitCode?: number | null;
  timedOut?: boolean;
  spillPath?: string;
}

export interface TurnResult {
  sessionId: string;
  turnId: string;
  events: MoteEvent[];
  text: string;
  thinking: string;
  toolCalls: ToolCallRecord[];
  stopReason?: StopReason | undefined;
  steps?: number | undefined;
  durationMs?: number | undefined;
  usage?: Usage | undefined;
  error?: string | undefined;
  trace?: TurnTrace | undefined;
  run?: TurnRun | undefined;
}

export type ApprovalHandler = (
  request: ApprovalRequest,
) => ApprovalDecision | boolean | Promise<ApprovalDecision | boolean>;

export type AskHandler = (request: AskRequest) => string | AskResponse | Promise<string | AskResponse>;

export type EventHandler = (event: MoteEvent) => void | Promise<void>;

// ---------------------------------------------------------------------------
// Gateway (multi-tenant cloud runtime control plane)
// ---------------------------------------------------------------------------

export interface GatewayRole {
  role: "viewer" | "member" | "admin" | "owner" | (string & {});
}

export interface GatewayUser {
  id: string;
  email: string;
  name?: string;
  created_at: string;
}

export interface GatewayMembership {
  user_id: string;
  tenant_id: string;
  role: GatewayRole["role"];
  email?: string;
  name?: string;
  tenant_name?: string;
}

export interface GatewayAuthResponse {
  token: string;
  user: GatewayUser;
  memberships: GatewayMembership[];
}

export interface GatewayQuotas {
  max_sessions?: number;
  max_storage_bytes?: number;
  max_daily_prompts?: number;
  max_upload_bytes?: number;
}

export interface GatewayWorkspace {
  id: string;
  tenant_id: string;
  name: string;
  status: string;
  quotas: GatewayQuotas;
  created_at: string;
  updated_at: string;
}

export interface GatewayUsage {
  workspace_id: string;
  sessions: number;
  storage_bytes: number;
  daily_prompts: number;
  day: string;
  quotas: GatewayQuotas;
}

export interface GatewaySessionRecord {
  id: string;
  workspace_id: string;
  user_id?: string;
  title?: string;
  created_at: string;
  updated_at: string;
}

export interface GatewayFileRecord {
  id: string;
  workspace_id: string;
  session_id: string;
  user_id?: string;
  name: string;
  kind: string;
  size: number;
  sha256: string;
  path?: string;
  status?: string;
  created_at: string;
}

export interface GatewayUploadInit {
  id: string;
  upload_url: string;
  expires_in: number;
  max_bytes: number;
}

export interface GatewayDownloadURL {
  url: string;
  expires_in: number;
}

// ---------------------------------------------------------------------------
// Client options and streaming controls
// ---------------------------------------------------------------------------

export interface ReconnectOptions {
  /** Maximum reconnect attempts before giving up. Default 5. Use Infinity to retry forever. */
  attempts?: number;
  /** Initial backoff delay in milliseconds. Default 250. */
  baseDelayMs?: number;
  /** Maximum backoff delay in milliseconds. Default 5000. */
  maxDelayMs?: number;
  /** Called before each reconnect attempt. */
  onReconnect?: (info: { attempt: number; delayMs: number; lastEventId?: string; error?: unknown }) => void;
}

export interface StreamEventsOptions {
  /** Resume after this sequence number (`Last-Event-ID`). */
  lastEventId?: string | number;
  signal?: AbortSignal;
  /** Enable automatic reconnects on transport errors or early stream end. */
  reconnect?: boolean | ReconnectOptions;
}

export interface RunOptions {
  onEvent?: EventHandler;
  onApproval?: ApprovalHandler;
  onAsk?: AskHandler;
  /** Structured output JSON Schema (object or pre-serialized JSON string). */
  outputSchema?: JsonObject | string;
  images?: ImageAttachment[];
  /** Forwarded as the HTTP `Idempotency-Key` header (HTTP transports only). */
  idempotencyKey?: string;
  /** Forwarded as the HTTP `X-Request-ID` header (HTTP transports only). */
  requestId?: string;
  /** Queue behaviour when the session is busy. Default `reject` (HTTP 409). */
  queueMode?: "reject" | "enqueue";
  /** Abort the stream (and cancel the active turn) when triggered. */
  signal?: AbortSignal;
  /** Reconnect automatically when the event stream drops. Default true. */
  autoReconnect?: boolean;
  /** Cancel the active server turn when `signal` aborts. Default true. */
  cancelOnAbort?: boolean;
  /** Maximum wall-clock duration in milliseconds for the turn stream. Default 600_000. */
  timeoutMs?: number;
}
