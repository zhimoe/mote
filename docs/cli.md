# 命令行与脚本

从仓库根目录构建 `go build -o bin/mote ./cmd/mote`。下列命令使用本地二进制，已安装时可替换为 `mote`。交互式操作见 [TUI 命令](tui-commands.md)。

## 查找命令

`mote --help` 按启动示例、工作区与会话、扩展与集成、通用选项、单次执行选项、Providers 和 Help 分组列出入口。`mote run --help` 查看脚本用法。进入终端后，输入 `/help` 浏览交互命令，或用 `/help coding` 和 `/help context` 查看分组与单项说明。TUI、单次执行（`-p` / `run` / `exec`）与 `serve` 启动时会在后台准备共享 Python/Node 运行环境；`rpc` 与 `acp` 不主动触发准备，仅使用已有环境，详见[运行参数](configuration.md#运行参数)。

## 带问题启动交互会话

```sh
./bin/mote
./bin/mote "检查当前项目"
./bin/mote -- "doctor"
./bin/mote -- "--help"
```

`mote` 打开 TUI 等待输入；带位置参数时打开 TUI 并按当前审批模式自动发送一次首条消息，回答后可继续对话。已有子命令优先解析，因此与子命令重名或以 `-` 开头的文本使用 `--` 传入。选项可放在提示词前后，`--` 之后全部视为提示词。`mote -p "…"` 仍是单次执行并退出的脚本入口；帮助和参数错误不会创建运行时或触发模型请求。

## 单次调用

```sh
# Headless scripting
./bin/mote -p "Summarize this repository" --output-format json
./bin/mote --print "Summarize @README.md" --output-format text
./bin/mote -p "Describe this diagram" --image /path/to/diagram.png --json

# Validate output against inline JSON Schema or a schema file
./bin/mote --output-schema '{"type":"object","required":["summary"]}' -p 'Reply as JSON with a summary field'

# ACP mode for editors
./bin/mote acp

# Diagnostics and audit
./bin/mote doctor
./bin/mote audit
```

`-p`、`run`、`exec` 只支持同步委派。`--json` 输出单个结果对象，`--output-format stream-json` 输出逐行事件。没有位置参数时从 stdin 读取，超过 2 MiB 拒绝。已有会话的单次 `--approval` 只作用于当前轮次，交互模式则保存设置。已保存的计划在退出前保持只读。

用 `mote acp` 为编辑器提供 ACP 服务，用 `mote rpc` 启动双向 JSON-RPC 2.0 stdio 服务。`mote acp` 在 `initialize` 中声明 `promptCapabilities.image=true`，`session/prompt` 支持 `text` 与 `image` 内容块：图片需为 `image/*` MIME 类型和 base64 数据，单次最多 4 张、解码后合计不超过 20 MiB；无效块或超限返回 JSON-RPC 错误且不回显图片数据。嵌入示例见 [SDK](sdk.md)。

## 本地服务与宿主

`mote serve` 启动内嵌 Web Terminal、HTTP/SSE/WS API 与可选文件服务，常用参数：

| 参数 | 说明 |
|---|---|
| `--host`、`--port` | 监听地址和端口；`--port 0` 选择临时端口。默认 `127.0.0.1` 与 `4096`。 |
| `--token` | 固定 Bearer Token；非回环地址未指定时自动生成。 |
| `--files` | 启用认证上传、挂载注册与产物发布/下载。 |
| `--no-web` | 关闭内嵌 Web Terminal UI，仅提供 API。 |
| `--print-ready` | 监听成功后向 stdout 输出单行 JSON：`type=ready`、`protocol_version`、`version`、`url`、`workspace`、`pid`；仅自动生成令牌时附加 `token`，之后 stdout 静默。普通启动日志不打印令牌。 |
| `--exit-on-stdin-close` | stdin 读到 EOF 时优雅关闭，便于宿主管理子进程。 |

完整 HTTP 路由、认证与文件契约见 [Web API](web-api.md)。扩展与持久化浏览器管理使用 `mote mcp [status]`、`mote mcp login|logout SERVER`、`mote skills`、`mote plugins` 和 `mote browser status|login [URL]|preview [PAGE_ID]|stop|clear PROFILE_PATH`；远程 MCP 授权与浏览器配置见[配置说明](configuration.md#远程-mcp-oauth)与[执行环境与验收](configuration.md#执行环境与验收)。

## 审查与回退

先用 `/changes` 查看当前分支的文件快照。需要撤销局部改动时，按 [TUI 操作说明](tui-commands.md#本地修改与回退)选择文件或代码块。要回到指定消息，可执行下列命令，先把两个环境变量设为实际 ID。

```sh
mote sessions rewind "$SESSION_ID" "$MESSAGE_ID"
```

回退先检查必需的快照和已记录的内容摘要。每个文件版本最多 8 MiB。文件全部恢复后才移动会话分支。若替换或分支更新失败，Mote 会尝试逆序恢复已经写入的文件。并发修改会阻止覆盖，进程崩溃也可能留下部分改动。

新建的编辑记录在写入前保存原始内容和权限。未完成的记录需要核对实际文件，旧快照可能缺少摘要或权限信息。Shell、上传和外部 MCP 的副作用不在回退范围内。
