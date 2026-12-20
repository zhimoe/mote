// Command mote-cloud-mock-llm is a deterministic OpenAI-compatible model used
// by the local demo and E2E tests. It drives real Mote tool calls inside the
// sandbox: load_skill, run_command (Python analysis), publish_artifact, and MCP.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

type chatMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	Stream        bool `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func textOf(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, part := range v {
			if m, ok := part.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					b.WriteString(t)
					b.WriteString("\n")
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

type decision struct {
	Text     string
	ToolName string
	ToolArgs map[string]any
}

const analysisScript = `python3 - <<'PY'
import csv, glob, html, os
os.makedirs("outputs", exist_ok=True)
rows = []
fields = []
src = None
paths = sorted(glob.glob("mote-upload-*/*.csv")) + sorted(glob.glob("mote-upload-*/*.tsv"))
if not paths:
    paths = sorted(glob.glob("*.csv")) + sorted(glob.glob("*.tsv"))
if paths:
    src = paths[0]
    delim = "\t" if src.lower().endswith(".tsv") else ","
    with open(src, "r", encoding="utf-8-sig", newline="") as f:
        reader = csv.DictReader(f, delimiter=delim)
        rows = list(reader)
        fields = reader.fieldnames or []
lines = ["# 数据分析报告", ""]
if src:
    lines += ["- 源文件：" + os.path.basename(src), "- 数据行数：" + str(len(rows)), "- 字段：" + "、".join(fields), ""]
    numeric = {}
    for col in fields:
        vals = []
        for r in rows:
            try:
                vals.append(float((r.get(col) or "").replace(",", "")))
            except Exception:
                pass
        if rows and len(vals) == len(rows) and vals:
            numeric[col] = vals
    if numeric:
        lines += ["## 数值字段统计", "", "| 字段 | 合计 | 均值 | 最小值 | 最大值 |", "| --- | ---: | ---: | ---: | ---: |"]
        for col, vals in numeric.items():
            lines.append("| %s | %.2f | %.2f | %.2f | %.2f |" % (col, sum(vals), sum(vals)/len(vals), min(vals), max(vals)))
        lines.append("")
    cats = [c for c in fields if c not in numeric]
    chart_items = []
    if cats and numeric and rows:
        key = cats[0]
        num = list(numeric.keys())[0]
        agg = {}
        for r in rows:
            try:
                v = float((r.get(num) or "0").replace(",", ""))
            except Exception:
                v = 0.0
            k = (r.get(key) or "未分类").strip() or "未分类"
            agg[k] = agg.get(k, 0.0) + v
        chart_items = sorted(agg.items(), key=lambda kv: kv[1], reverse=True)
        lines += ["## 分组汇总（" + key + " → " + num + "）", "", "| " + key + " | " + num + " 合计 |", "| --- | ---: |"]
        for k, v in chart_items:
            lines.append("| %s | %.2f |" % (k, v))
        lines.append("")
        with open("outputs/summary.csv", "w", encoding="utf-8", newline="") as f:
            w = csv.writer(f)
            w.writerow([key, num + "_sum"])
            for k, v in chart_items:
                w.writerow([k, "%.2f" % v])
    else:
        chart_items = [(col, sum(numeric[col])) for col in list(numeric.keys())[:8]] if numeric else []
        with open("outputs/summary.csv", "w", encoding="utf-8", newline="") as f:
            w = csv.writer(f)
            w.writerow(["field", "non_empty"])
            for col in fields:
                w.writerow([col, sum(1 for r in rows if (r.get(col) or "").strip())])
    preview = rows[:5]
    if preview:
        lines += ["## 数据预览（前 5 行）", "", "| " + " | ".join(fields) + " |", "| " + " | ".join(["---"] * len(fields)) + " |"]
        for r in preview:
            lines.append("| " + " | ".join((r.get(c) or "").replace("|", "/").replace("\n", " ") for c in fields) + " |")
        lines.append("")
else:
    lines += ["- 源文件：未检测到上传的 CSV / TSV 文件", "- 本次基于会话内容生成了示例分析报告。", "", "## 建议", "", "上传 CSV 或 TSV 文件后再次发送分析指令，即可获得字段统计、分组汇总与图表。", ""]
    with open("outputs/summary.csv", "w", encoding="utf-8", newline="") as f:
        w = csv.writer(f)
        w.writerow(["item", "status"])
        w.writerow(["report", "generated"])
        w.writerow(["chart", "generated"])
    chart_items = [("示例数据", 3), ("自动报告", 2), ("可视化", 1)]
chart_items = (chart_items or [("示例", 1)])[:8]
W, H = 640, 360
pad_l, pad_b, pad_t = 48, 48, 36
maxv = max([abs(v) for _, v in chart_items] or [1]) or 1
bw = (W - pad_l - 24) / max(len(chart_items), 1)
plot_h = H - pad_b - pad_t
parts = ['<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d">' % (W, H, W, H),
         '<rect width="100%" height="100%" fill="#f7f6f2"/>',
         '<text x="%d" y="24" font-family="sans-serif" font-size="16" fill="#15251f">分组汇总图表</text>' % pad_l]
for i, (label, value) in enumerate(chart_items):
    h = max(2.0, abs(value) / maxv * plot_h)
    x = pad_l + i * bw + bw * 0.18
    y = H - pad_b - h
    parts.append('<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="6" fill="#1f7a5c"/>' % (x, y, bw * 0.64, h))
    parts.append('<text x="%.1f" y="%d" text-anchor="middle" font-family="sans-serif" font-size="11" fill="#5b6862">%s</text>' % (x + bw * 0.32, H - pad_b + 18, html.escape(str(label)[:12])))
    parts.append('<text x="%.1f" y="%.1f" text-anchor="middle" font-family="sans-serif" font-size="11" fill="#15251f">%.1f</text>' % (x + bw * 0.32, y - 6, value))
parts.append('<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="#c9d2cd"/>' % (pad_l - 8, H - pad_b, W - 16, H - pad_b))
parts.append('</svg>')
with open("outputs/chart.svg", "w", encoding="utf-8") as f:
    f.write("\n".join(parts))
with open("outputs/report.md", "w", encoding="utf-8") as f:
    f.write("\n".join(lines).strip() + "\n")
print("analysis complete | source=%s | rows=%d | artifacts=outputs/report.md,outputs/summary.csv,outputs/chart.svg" % (os.path.basename(src) if src else "none", len(rows) if src else 0))
PY`

var namePattern = regexp.MustCompile(`<name>([^<]+)</name>`)

func containsAny(text string, needles ...string) bool {
	lower := strings.ToLower(text)
	for _, n := range needles {
		if strings.Contains(lower, strings.ToLower(n)) {
			return true
		}
	}
	return false
}

func decide(req chatRequest) decision {
	lastUserIdx := -1
	userText := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			lastUserIdx = i
			userText = strings.TrimSpace(textOf(req.Messages[i].Content))
			break
		}
	}
	systemText := ""
	for _, m := range req.Messages {
		if m.Role == "system" {
			systemText += textOf(m.Content) + "\n"
		}
	}
	if lastUserIdx < 0 {
		return decision{Text: "你好，我是 Mote Cloud 的演示模型。请发送消息开始对话。"}
	}
	available := map[string]bool{}
	for _, t := range req.Tools {
		available[t.Function.Name] = true
	}
	calls := []string{}
	callArgs := map[string]map[string]any{}
	toolResults := []string{}
	lastMCPResult := ""
	lastSkillResult := ""
	lastRunResult := ""
	for _, m := range req.Messages[lastUserIdx+1:] {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				calls = append(calls, tc.Function.Name)
				args := map[string]any{}
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
				callArgs[tc.Function.Name+"|"+fmt.Sprint(args["path"])] = args
			}
		}
		if m.Role == "tool" {
			content := strings.TrimSpace(textOf(m.Content))
			toolResults = append(toolResults, content)
			if strings.HasPrefix(m.Name, "mcp__") {
				lastMCPResult = content
			}
			if m.Name == "load_skill" {
				lastSkillResult = content
			}
			if m.Name == "run_command" {
				lastRunResult = content
			}
		}
	}
	hasCalled := func(name string) bool {
		for _, c := range calls {
			if c == name {
				return true
			}
		}
		return false
	}

	wantSkill := containsAny(userText, "技能", "skill")
	wantWork := containsAny(userText, "分析", "analyze", "analysis", "报告", "report", "csv", "图表", "chart", "汇总", "表格", "数据", "周报", "月报", "报表")
	wantMCP := containsAny(userText, "mcp", "天气", "weather", "汇率", "外部工具")

	// 1. Load a matching skill first.
	if wantSkill && available["load_skill"] && !hasCalled("load_skill") {
		names := namePattern.FindAllStringSubmatch(systemText, -1)
		chosen := ""
		for _, match := range names {
			n := strings.TrimSpace(match[1])
			if n != "" && strings.Contains(strings.ToLower(userText), strings.ToLower(n)) {
				chosen = n
				break
			}
		}
		if chosen == "" {
			for _, match := range names {
				n := strings.TrimSpace(match[1])
				if n != "" && n != "docx" && n != "xlsx" && n != "pdf" && n != "pptx" {
					chosen = n
					break
				}
			}
		}
		if chosen == "" && len(names) > 0 {
			chosen = strings.TrimSpace(names[0][1])
		}
		if chosen != "" {
			return decision{ToolName: "load_skill", ToolArgs: map[string]any{"name": chosen}}
		}
	}

	// 2. Analyze files / produce deliverables with real tools.
	artifactPaths := []string{"outputs/report.md", "outputs/summary.csv", "outputs/chart.svg"}
	if wantWork && available["run_command"] {
		if !hasCalled("run_command") {
			return decision{ToolName: "run_command", ToolArgs: map[string]any{"command": analysisScript, "timeout_ms": 120000}}
		}
		if available["publish_artifact"] {
			for _, p := range artifactPaths {
				if _, done := callArgs["publish_artifact|"+p]; !done {
					return decision{ToolName: "publish_artifact", ToolArgs: map[string]any{"path": p}}
				}
			}
		}
	}

	// 3. Call the first configured MCP tool (last, to avoid taint re-approval on exec).
	if wantMCP {
		for _, t := range req.Tools {
			name := t.Function.Name
			if !strings.HasPrefix(name, "mcp__") {
				continue
			}
			mcpCount := 0
			for _, c := range calls {
				if strings.HasPrefix(c, "mcp__") {
					mcpCount++
				}
			}
			if mcpCount > 0 {
				break
			}
			args := map[string]any{}
			if props, ok := t.Function.Parameters["properties"].(map[string]any); ok {
				city := "深圳"
				for _, candidate := range []string{"北京", "上海", "广州", "深圳", "杭州", "成都", "武汉", "西安", "南京", "重庆"} {
					if strings.Contains(userText, candidate) {
						city = candidate
						break
					}
				}
				for key, raw := range props {
					pm, _ := raw.(map[string]any)
					typ, _ := pm["type"].(string)
					if typ != "string" {
						continue
					}
					switch strings.ToLower(key) {
					case "city", "location", "place", "城市":
						args[key] = city
					case "query", "q", "keyword", "text", "prompt":
						args[key] = userText
					default:
						if en, _ := pm["enum"].([]any); len(en) > 0 {
							args[key] = en[0]
						} else {
							args[key] = city
						}
					}
				}
			}
			return decision{ToolName: name, ToolArgs: args}
		}
	}

	// 4. Final answer.
	var b strings.Builder
	skillLabel := ""
	if lastSkillResult != "" {
		for _, line := range strings.Split(lastSkillResult, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "# Skill:") {
				skillLabel = strings.TrimSpace(strings.TrimPrefix(line, "# Skill:"))
				break
			}
		}
		if skillLabel == "" {
			skillLabel = "已加载"
		}
	}
	if wantWork && lastRunResult != "" {
		b.WriteString("## 分析完成\n\n")
		b.WriteString("我已读取工作区中的文件，完成统计汇总，并生成了可直接查看与下载的产物。\n\n")
		if skillLabel != "" {
			b.WriteString("- 已按技能 **" + skillLabel + "** 的说明执行\n")
		}
		b.WriteString("- 报告包含数据概览、数值字段统计、分组汇总与数据预览\n")
		b.WriteString("- 所有产物已发布到本对话，可在回复下方或右侧「产物」面板预览与下载\n\n")
		b.WriteString("| 产物 | 说明 |\n| --- | --- |\n")
		b.WriteString("| `report.md` | 完整 Markdown 分析报告 |\n")
		b.WriteString("| `summary.csv` | 分组汇总数据表 |\n")
		b.WriteString("| `chart.svg` | 分组汇总柱状图 |\n\n")
		if snippet := strings.TrimSpace(lastRunResult); snippet != "" {
			if len(snippet) > 360 {
				snippet = snippet[:360] + "…"
			}
			b.WriteString("```text\n" + snippet + "\n```\n\n")
		}
		b.WriteString("你可以继续追问某个字段的含义，或让我基于报告生成新的文档。")
		if lastMCPResult != "" {
			snippet := lastMCPResult
			if len(snippet) > 500 {
				snippet = snippet[:500] + "…"
			}
			b.WriteString("\n\n**MCP 工具返回**\n\n```text\n" + snippet + "\n```")
		}
		return decision{Text: b.String()}
	}
	if lastMCPResult != "" {
		b.WriteString("已通过已配置的 MCP 服务完成调用，结果如下：\n\n```text\n")
		snippet := lastMCPResult
		if len(snippet) > 1200 {
			snippet = snippet[:1200] + "…"
		}
		b.WriteString(snippet)
		b.WriteString("\n```\n\n")
		if skillLabel != "" {
			b.WriteString("同时已加载技能 **" + skillLabel + "**。\n")
		}
		b.WriteString("你可以继续提问，或让我把结果整理成报告。")
		return decision{Text: b.String()}
	}
	if skillLabel != "" {
		snippet := lastSkillResult
		if len(snippet) > 900 {
			snippet = snippet[:900] + "…"
		}
		return decision{Text: "已加载技能 **" + skillLabel + "**，并读取到以下说明：\n\n```markdown\n" + snippet + "\n```\n\n你可以继续告诉我具体任务，我会按照该技能执行。"}
	}
	if wantWork {
		return decision{Text: "当前会话的 Agent 工作区没有提供文件执行工具，因此无法生成产物。请确认会话配置后重试。"}
	}
	return decision{Text: "收到你的消息：" + truncate(userText, 200) + "\n\n我是 Mote Cloud 的本地演示模型（Mock LLM），可以稳定驱动真实工具调用。你可以试试：\n\n- 上传一个 CSV 文件，然后说「请分析上传的 CSV 数据并生成报告和图表」\n- 在个人中心配置 MCP 后，说「查询深圳天气」（调用 MCP 工具）\n- 上传技能后，说「使用技能 <技能名> 帮我完成任务」"}
}

func truncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

func writeSSE(w io.Writer, v any) {
	data, _ := json.Marshal(v)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
}

func main() {
	addr := os.Getenv("MOCK_LLM_LISTEN")
	if addr == "" {
		addr = ":4010"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"mote-cloud-mock","object":"model","owned_by":"mock"}]}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req chatRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		dec := decide(req)
		model := req.Model
		if model == "" {
			model = "mote-cloud-mock"
		}
		id := fmt.Sprintf("chatcmpl-mock-%d", time.Now().UnixNano())
		usage := map[string]any{"prompt_tokens": 120, "completion_tokens": 40, "total_tokens": 160}
		log.Printf("decision tool=%q text_len=%d messages=%d tools=%d", dec.ToolName, len(dec.Text), len(req.Messages), len(req.Tools))
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			msg := map[string]any{"role": "assistant", "content": dec.Text}
			finish := "stop"
			if dec.ToolName != "" {
				finish = "tool_calls"
				args, _ := json.Marshal(dec.ToolArgs)
				msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
					"id": "call_" + fmt.Sprint(time.Now().UnixNano()), "type": "function",
					"function": map[string]any{"name": dec.ToolName, "arguments": string(args)},
				}}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model,
				"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage,
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, _ := w.(http.Flusher)
		base := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model}
		emit := func(delta map[string]any, finish any) {
			chunk := map[string]any{}
			for k, v := range base {
				chunk[k] = v
			}
			chunk["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
			writeSSE(w, chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
		emit(map[string]any{"role": "assistant", "content": ""}, nil)
		if dec.ToolName != "" {
			args, _ := json.Marshal(dec.ToolArgs)
			emit(map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_" + fmt.Sprint(time.Now().UnixNano()), "type": "function",
				"function": map[string]any{"name": dec.ToolName, "arguments": string(args)},
			}}}, nil)
			emit(map[string]any{}, "tool_calls")
		} else {
			runes := []rune(dec.Text)
			step := 24
			if len(runes) <= step {
				emit(map[string]any{"content": dec.Text}, nil)
			} else {
				for i := 0; i < len(runes); i += step {
					end := min(i+step, len(runes))
					emit(map[string]any{"content": string(runes[i:end])}, nil)
					time.Sleep(12 * time.Millisecond)
				}
			}
			emit(map[string]any{}, "stop")
		}
		if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
			usageChunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{}, "usage": usage}
			writeSSE(w, usageChunk)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})
	log.Printf("mote-cloud-mock-llm listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
