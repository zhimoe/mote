// Official Mote TypeScript SDK — universal entry (fetch + SSE).
// Import MoteRpcClient from `mote-sdk/rpc` for Node.js subprocess embedding.

export const VERSION = "2.4.1";

export * from "./types.js";
export * from "./errors.js";
export { parseSSE, type SSEMessage } from "./sse.js";
export { MoteClient, type MoteClientOptions, type PromptOptions, type UploadContent } from "./http.js";
export {
  MoteGatewayClient,
  type MoteGatewayClientOptions,
  type GatewayPromptOptions,
  type GatewayUploadContent,
} from "./gateway.js";
export {
  runStreamedTurn,
  waitForTurn,
  resolveApproval,
  resolveAsk,
  type RunAdapter,
  type StartPromptOptions,
  type WaitForTurnOptions,
} from "./runner.js";
