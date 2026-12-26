# Agent 配置与使用

以下是可选配置片段。合并到已有配置即可。不会自动安装语言服务器、上传仓库索引或启用远端遥测。

```json
{
  "agent": {
    "lsp": true,
    "shell_snapshots": true,
    "openapi_files": ["api.yaml"]
  },
  "profiles": {
    "responses-main": {
      "provider": "responses",
      "model": "gpt-4.1",
      "api_key_env": "OPENAI_API_KEY",
      "capabilities": {"vision": true, "tools": true, "structured_output": true},
      "fallback": {
        "provider": "gemini",
        "model": "gemini-2.5-flash",
        "api_key_env": "GEMINI_API_KEY"
      }
    }
  }
}
```

只启用实际需要的配置。没有本地描述文件时省略 openapi_files。配置 fallback 会允许将对话和工具上下文发送到第二个服务，需单独配置密钥。仅在尚无输出并且主服务遇到可重试故障时尝试切换。备用请求不继承主服务请求头。模型能力还可覆盖 reasoning 和 temperature。responses 使用 /v1 基址，gemini 使用 /v1beta 基址。已有 openai 继续使用 Chat Completions。

## 编码

通过 tool_search 查找以下按需工具。

- repo_map 使用 Go AST 解析符号和起止行，其他语言使用声明模式。query 可按名称、路径和代码关键词排序。索引按文件内容摘要在进程内复用。单文件限制 1 MiB，单次扫描 64 MiB，可通过 path 缩小范围。
- lsp 仅在受信任工作区且启用 agent.lsp 后注册。需要可用的只读禁网原生沙箱和 PATH 中的 gopls、pyright-langserver、typescript-language-server、rust-analyzer、clangd 或 jdtls。按请求启动，行列从 1 开始，列按 UTF-16 单元计。支持 definition、implementation、references、hover、documentSymbol、prepareCallHierarchy 和 diagnostics。edit_file、write_file 成功后等待最多六秒获取诊断。
- project_check 支持 test、typecheck、lint、format，依据根目录的 go.mod、Cargo.toml、package.json 或 pyproject.toml 选择命令。可显式指定 manifest。目标模式的 --verify auto 使用相同的测试选择逻辑。
- GitHub 和 GitLab 工作流由可选的 [GitHub Skill](../skills/github/SKILL.md) 与 [GitLab Skill](../skills/gitlab/SKILL.md) 提供。将需要的目录复制到 ~/.agents/skills/，或在配置中设置 `"skills_dirs": ["/absolute/path/to/mote/skills"]`。重载后按需调用已安装并登录的官方 gh 或 glab。命令通过 run_command 执行。只使用本地 Git 时无需安装平台 CLI。
- 受信任工作区可从 OpenAPI 3 的第一个固定 HTTP(S) server 生成 api_ 前缀的 GET 工具。要求 operationId 和内联 path、query 参数，参数以字符串传递。执行使用 web_fetch，不自动注入 API 凭据。
- browser 新增 viewport、styles、box、errors。web_fetch 的文本结果可用 offset 按 Unicode 字符分页或用 find 定位。
- 前台 Shell 快照默认关闭。启用后只扫描可读可写的普通文件，排除敏感路径、符号链接、Git 元数据和常见依赖及构建目录。每次扫描上限为 10000 个文件和 64 MiB，并受单文件快照上限约束。超过预算会提示。命令执行期间其他进程的修改也可能被记录，回退前应查看预览。后台命令、外部操作和未记录的文件无法恢复。

## 指令和插件

受信任工作区的 read_file 和 list_dir 返回沿途子目录的 AGENTS.md。同级非空 AGENTS.override.md 优先。新建文件前先查看目标目录。Skills 额外发现用户及受信任项目的 .claude/skills 和 .codex/skills。兼容 license、metadata、compatibility 和 allowed-tools，后者只作声明，不授予权限。

插件可订阅 turn_start、turn_end、subagent_start、subagent_stop、pre_compact、post_compact、permission_request、file_changed、tool_failure。这些事件只用于通知。阻止执行仍用 before_tool 或 user_prompt。

设置宿主环境变量 OTEL_EXPORTER_OTLP_TRACES_ENDPOINT 为完整 OTLP/HTTP traces URL 可启用每轮一个 JSON span。只发送耗时、用量、估算成本与状态。禁网时关闭。导出超时一秒，失败不影响任务结果。

[HTTP、SDK 与任务调度](web-api.md#自主目标与定时任务)
