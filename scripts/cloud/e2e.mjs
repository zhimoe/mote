#!/usr/bin/env node
// End-to-end verification for Mote Cloud through the random-routing nginx LB.
// Phase 1: register → skill upload → MCP config/probe → upload CSV → streamed
//          analysis turn with SSE disconnect/resume → artifact preview/download
//          → follow-up turn.
// Phase 2 (after `sandboxd` restart): verify history/artifacts recover and a new
//          turn runs in a freshly restarted worker under a rotated token.
import { readFile, writeFile } from 'node:fs/promises'

const BASE = (process.env.MOTE_CLOUD_URL || 'http://127.0.0.1:28080').replace(/\/$/, '')
const STATE_FILE = process.env.MOTE_E2E_STATE || '/tmp/mote-cloud-e2e-state.json'
const PHASE = process.argv[2] || 'main'

const instances = new Set()
let step = 0
function ok(message) {
  step++
  console.log(`  ✓ ${String(step).padStart(2, '0')} ${message}`)
}
function assert(cond, message) {
  if (!cond) throw new Error(`assertion failed: ${message}`)
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

async function req(method, path, { token, body, raw, headers = {}, expect } = {}) {
  const h = { Accept: 'application/json', ...headers }
  if (token) h.Authorization = `Bearer ${token}`
  let payload
  if (raw !== undefined) {
    payload = raw
  } else if (body instanceof FormData) {
    payload = body
  } else if (body !== undefined) {
    h['Content-Type'] = 'application/json'
    payload = JSON.stringify(body)
  }
  const resp = await fetch(BASE + path, { method, headers: h, body: payload })
  const inst = resp.headers.get('x-mote-instance')
  if (inst) instances.add(inst)
  const text = await resp.text()
  let data = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      data = text
    }
  }
  if (expect !== undefined && resp.status !== expect) {
    throw new Error(`${method} ${path}: expected ${expect}, got ${resp.status}: ${text.slice(0, 400)}`)
  }
  if (expect === undefined && !resp.ok) {
    throw new Error(`${method} ${path}: HTTP ${resp.status}: ${text.slice(0, 400)}`)
  }
  return { status: resp.status, data, headers: resp.headers, instance: inst, text }
}

async function readSSE(token, sid, cursor, { abortAfter = 0, maxSeconds = 45 } = {}) {
  const deadline = Date.now() + maxSeconds * 1000
  const events = []
  let lastSeq = cursor
  let reconnects = 0
  const seenInstances = []
  for (let attempt = 0; attempt < 5; attempt++) {
    if (Date.now() > deadline) throw new Error('SSE timeout')
    const ctrl = new AbortController()
    const timer = setTimeout(() => ctrl.abort(), Math.max(1000, deadline - Date.now()))
    let resp
    try {
      resp = await fetch(`${BASE}/api/sessions/${sid}/events`, {
        headers: { Authorization: `Bearer ${token}`, Accept: 'text/event-stream', 'Last-Event-ID': String(lastSeq) },
        signal: ctrl.signal,
      })
    } catch (err) {
      clearTimeout(timer)
      throw new Error(`SSE connect failed: ${err.message}`)
    }
    const inst = resp.headers.get('x-mote-instance')
    if (inst) {
      instances.add(inst)
      seenInstances.push(inst)
    }
    if (!resp.ok) {
      clearTimeout(timer)
      const body = await resp.text()
      throw new Error(`SSE HTTP ${resp.status}: ${body.slice(0, 300)}`)
    }
    const reader = resp.body.getReader()
    const decoder = new TextDecoder()
    let buf = ''
    let reconnect = false
    try {
      while (true) {
        const { done, value } = await reader.read()
        if (done) break
        buf += decoder.decode(value, { stream: true })
        let idx
        while ((idx = buf.indexOf('\n\n')) >= 0) {
          const raw = buf.slice(0, idx)
          buf = buf.slice(idx + 2)
          const dataLines = raw
            .split('\n')
            .filter((l) => l.startsWith('data:'))
            .map((l) => l.slice(5).trim())
          if (!dataLines.length) continue
          let ev
          try {
            ev = JSON.parse(dataLines.join('\n'))
          } catch {
            continue
          }
          if (ev.type === 'resync_required') {
            reconnect = true
            reconnects++
            break
          }
          if (typeof ev.seq === 'number') {
            if (ev.seq <= lastSeq) continue
            lastSeq = ev.seq
          }
          events.push(ev)
          if (ev.type === 'done') {
            ctrl.abort()
            clearTimeout(timer)
            return { events, lastSeq, done: ev, reconnects, seenInstances }
          }
        }
        if (reconnect) break
        if (abortAfter > 0 && attempt === 0 && reconnects === 0 && events.length >= abortAfter) {
          reconnects++
          reconnect = true
          break
        }
      }
    } catch (err) {
      if (err.name !== 'AbortError') {
        clearTimeout(timer)
        throw err
      }
    }
    clearTimeout(timer)
    ctrl.abort()
    if (!reconnect) {
      // Upstream ended without done; retry from lastSeq if time remains.
    }
    await sleep(120)
  }
  throw new Error(`SSE did not complete; got ${events.length} events, types=${events.map((e) => e.type).join(',')}`)
}

async function runTurn(token, sid, content, fileIds, opts = {}) {
  const prompt = await req('POST', `/api/sessions/${sid}/prompt`, { token, body: { content, file_ids: fileIds }, expect: 202 })
  ok(`prompt accepted via ${prompt.instance} (turn ${prompt.data.turn_id.slice(0, 8)}…, cursor ${prompt.data.cursor})`)
  const stream = await readSSE(token, sid, prompt.data.cursor, opts)
  ok(`SSE completed via [${stream.seenInstances.join(', ')}], ${stream.events.length} events, reconnects=${stream.reconnects}`)
  return { prompt: prompt.data, stream }
}

function toolNames(events) {
  return events.filter((e) => e.type === 'tool_call_start').map((e) => e.payload?.tool_name)
}

async function waitIdle(token, sid, predicate, timeoutMs = 20000) {
  const deadline = Date.now() + timeoutMs
  let last
  while (Date.now() < deadline) {
    const res = await req('GET', `/api/sessions/${sid}`, { token, expect: 200 })
    last = res.data
    if (!last.state.busy && predicate(last)) return last
    await sleep(250)
  }
  throw new Error(`session did not reach expected state: ${JSON.stringify({ status: last?.session?.status, busy: last?.state?.busy, messages: last?.messages?.length, files: last?.files?.length })}`)
}

async function mainPhase() {
  console.log(`\n[1/2] Mote Cloud E2E against ${BASE}`)
  // 1. Random routing across replicas.
  const healthInstances = new Set()
  for (let i = 0; i < 24; i++) {
    const r = await fetch(BASE + '/healthz')
    const inst = r.headers.get('x-mote-instance')
    if (inst) healthInstances.add(inst)
    assert(r.status === 200, 'healthz status')
  }
  assert(healthInstances.size >= 2, `expected >=2 app replicas, saw ${healthInstances.size}`)
  ok(`random routing across ${healthInstances.size} replicas (${[...healthInstances].join(', ')})`)

  const email = `e2e-${Date.now()}@example.com`
  const reg = await req('POST', '/api/auth/register', { body: { email, password: 'password123', name: 'E2E Tester' }, expect: 201 })
  const token = reg.data.token
  ok(`registered ${email} via ${reg.instance}`)

  const caps = (await req('GET', '/api/capabilities', { expect: 200 })).data
  assert(caps.features.skills_upload && caps.features.mcp_http, 'capabilities features')
  assert(caps.demo_mcp_url, 'demo MCP URL advertised')
  ok(`capabilities: model=${caps.model}, upload=${caps.limits.max_upload_bytes}, demo MCP=${caps.demo_mcp_url}`)

  // 2. Personal skill upload.
  const skillMD = `---
name: e2e-skill
description: E2E 验证技能：按周整理关键进展与风险，输出结构化周报。
---

# E2E Skill

1. 输出结构化的周报。
2. 将结果写入 outputs/report.md。
`
  const fd = new FormData()
  fd.append('file', new Blob([skillMD], { type: 'text/markdown' }), 'e2e-skill.md')
  const skill = (await req('POST', '/api/skills', { token, body: fd, expect: 201 })).data
  assert(skill.slug === 'e2e-skill' && skill.enabled && skill.version === 1, 'skill created')
  ok(`skill uploaded: ${skill.name} (${skill.slug}, v${skill.version})`)

  // 3. MCP server config + live probe.
  const mcp = (
    await req('POST', '/api/mcp', {
      token,
      body: {
        name: 'E2E 演示天气', slug: 'e2e-weather', transport: 'http', url: caps.demo_mcp_url,
        headers: { 'X-E2E-Token': 'secret-value' }, enabled: true, require_confirmation: false, timeout_sec: 20,
      },
      expect: 201,
    })
  ).data
  assert(!JSON.stringify(mcp).includes('secret-value'), 'MCP secret must not be echoed')
  const probe = (await req('POST', `/api/mcp/${mcp.id}/test`, { token, body: {}, expect: 200 })).data
  assert(probe.ok && probe.tools.some((t) => t.name === 'get_weather'), 'MCP probe should list get_weather')
  ok(`MCP configured and probed: ${probe.tools.length} tools in ${probe.latency_ms} ms`)

  // 4. Create session; defaults include skill + MCP.
  const session = (await req('POST', '/api/sessions', { token, body: {}, expect: 201 })).data
  assert(session.selected_skill_ids.includes(skill.id), 'session selects uploaded skill')
  assert(session.selected_mcp_ids.includes(mcp.id), 'session selects MCP server')
  const sid = session.id
  ok(`session created: ${sid} (skills=${session.selected_skill_ids.length}, mcp=${session.selected_mcp_ids.length})`)

  // 5. Upload a CSV with a non-ASCII filename.
  const csvName = '销售 数据.csv'
  const csv = 'team,amount,status\n华东,1200.50,paid\n华北,800.00,paid\n华东,300.25,pending\n华南,500.00,paid\n西北,640.00,paid\n'
  const uploaded = (
    await req('POST', `/api/sessions/${sid}/files?name=${encodeURIComponent(csvName)}`, {
      token,
      raw: csv,
      headers: { 'Content-Type': 'application/octet-stream' },
      expect: 201,
    })
  ).data
  assert(uploaded.name === csvName && uploaded.kind === 'input' && uploaded.size === Buffer.byteLength(csv), 'upload metadata')
  ok(`CSV uploaded through LB and stored in COS: ${uploaded.name} (${uploaded.size} bytes)`)

  // 6. Main turn: skill + CSV analysis + artifacts + MCP, with a forced SSE reconnect.
  const content = '请使用技能 e2e-skill 分析上传的销售数据，生成周报和图表，并查询深圳天气'
  const turn = await runTurn(token, sid, content, [uploaded.id], { abortAfter: 4 })
  const names = toolNames(turn.stream.events)
  assert(turn.stream.done.payload?.stop_reason === 'stop', `stop reason: ${JSON.stringify(turn.stream.done.payload)}`)
  assert(names.includes('load_skill'), 'load_skill called')
  assert(names.includes('run_command'), 'run_command called')
  assert(names.filter((n) => n === 'publish_artifact').length === 3, '3 publish_artifact calls')
  assert(names.some((n) => n.startsWith('mcp__e2e_weather__get_weather')), 'MCP get_weather called')
  assert(turn.stream.reconnects >= 1, 'SSE reconnect exercised')
  const seqs = turn.stream.events.map((e) => e.seq)
  assert(seqs.every((s, i) => i === 0 || s > seqs[i - 1]), 'event sequence strictly increasing')
  ok(`turn tools: ${names.join(' → ')}`)

  let detail = await waitIdle(token, sid, (d) => d.files.filter((f) => f.kind === 'output').length >= 3)
  const outs = detail.files.filter((f) => f.kind === 'output')
  const report = outs.find((f) => f.name === 'report.md')
  const chart = outs.find((f) => f.name === 'chart.svg')
  const summary = outs.find((f) => f.name === 'summary.csv')
  assert(report && chart && summary, `expected 3 artifacts, got ${outs.map((f) => f.name)}`)
  assert(detail.session.title.includes('请使用技能'), 'title updated')
  assert(detail.runtime.mcp[0]?.connected && detail.runtime.mcp[0]?.tool_count >= 2, 'runtime MCP connected')
  assert(detail.messages.length >= 10, 'canonical messages mirrored')
  ok(`detail synced: ${detail.messages.length} messages, ${detail.files.length} files, MCP connected=${detail.runtime.mcp[0]?.tool_count} tools`)

  // 7. Artifact preview + download through different random replicas.
  const dl = await req('GET', `/api/sessions/${sid}/files/${report.id}/download`, { token, expect: 200 })
  assert(Buffer.isBuffer(dl.data) || typeof dl.text === 'string', 'download body')
  assert(dl.text.includes('数据分析报告') && dl.text.includes('amount'), 'report content contains analysis')
  const previewRes = await req('GET', `/api/sessions/${sid}/files/${report.id}/content?preview=1`, { token, expect: 200 })
  assert(previewRes.headers.get('x-preview-truncated') === '0', 'preview truncation header')
  const chartDl = await fetch(`${BASE}/api/sessions/${sid}/files/${chart.id}/download`, { headers: { Authorization: `Bearer ${token}` } })
  const chartText = await chartDl.text()
  assert(chartDl.ok && chartText.startsWith('<svg'), 'chart.svg downloaded from COS with SVG content')
  ok(`artifact download/preview verified: report.md ${report.size}B, chart.svg ${chartText.length} chars`)

  // 8. Follow-up turn exercising continuation and SSE resume mid-turn.
  const beforeCount = detail.messages.length
  const follow = await runTurn(token, sid, '你好，请用一句话介绍你自己', [], { abortAfter: 2 })
  assert(follow.stream.done.type === 'done' && follow.stream.done.payload?.stop_reason === 'stop', 'follow-up completed')
  detail = await waitIdle(token, sid, (d) => d.messages.length > beforeCount)
  assert(detail.messages.length > beforeCount, 'conversation continued')
  ok(`follow-up turn appended: messages ${beforeCount} → ${detail.messages.length}`)

  await writeFile(
    STATE_FILE,
    JSON.stringify({ token, sid, skillId: skill.id, mcpId: mcp.id, reportId: report.id, messageCount: detail.messages.length, fileCount: detail.files.length, email }, null, 2),
  )
  ok(`phase 1 complete; state saved to ${STATE_FILE}; observed replicas: ${[...instances].join(', ')}`)
}

async function recoverPhase() {
  console.log(`\n[2/2] Recovery after mock sandbox service restart against ${BASE}`)
  const state = JSON.parse(await readFile(STATE_FILE, 'utf8'))
  const { token, sid } = state
  // First request hits a freshly restarted worker (new token) via any replica.
  const detail = await waitIdle(token, sid, (d) => d.state.online && d.messages.length >= state.messageCount, 25000)
  assert(detail.files.length >= state.fileCount, 'files survive restart')
  assert(detail.runtime.mcp[0]?.connected, 'MCP reconnects after restart')
  ok(`session recovered on restarted worker: ${detail.messages.length} messages, ${detail.files.length} files, MCP connected`)

  const dl = await req('GET', `/api/sessions/${sid}/files/${state.reportId}/download`, { token, expect: 200 })
  assert(dl.text.includes('数据分析报告'), 'artifact still downloadable after restart')
  ok('archived artifact still downloadable from COS')

  const before = detail.messages.length
  const turn = await runTurn(token, sid, '请继续分析并给出下一步建议', [], { abortAfter: 3 })
  assert(turn.stream.done.payload?.stop_reason === 'stop', 'turn after worker restart completed')
  const after = await waitIdle(token, sid, (d) => d.messages.length > before && d.files.filter((f) => f.kind === 'output').length > state.fileCount - 1)
  assert(after.messages.length > before, 'messages grew after restart turn')
  ok(`new turn after worker restart succeeded: messages ${before} → ${after.messages.length}, files ${after.files.length}`)

  // Cleanup.
  await req('DELETE', `/api/sessions/${sid}`, { token, expect: 204 })
  await req('DELETE', `/api/skills/${state.skillId}`, { token, expect: 204 })
  await req('DELETE', `/api/mcp/${state.mcpId}`, { token, expect: 204 })
  const gone = await req('GET', `/api/sessions/${sid}`, { token, expect: 404 })
  assert(gone.status === 404, 'session deleted')
  ok('cleanup complete (session, skill, MCP deleted)')
  console.log(`\nPASS — recovery phase; observed replicas: ${[...instances].join(', ')}`)
}

try {
  if (PHASE === 'recover') await recoverPhase()
  else await mainPhase()
  console.log('\nMOTE CLOUD E2E: PASS')
} catch (err) {
  console.error(`\nMOTE CLOUD E2E: FAIL — ${err.stack || err.message}`)
  process.exit(1)
}
