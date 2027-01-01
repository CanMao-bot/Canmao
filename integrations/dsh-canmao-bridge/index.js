/**
 * dsh-canmao-bridge — Host half.
 *
 * A loopback HTTP bridge that lets Canmao (the QQ bot) control DSH task
 * sessions one-way and wake Canmao when a task turn finishes:
 *
 *   Canmao  --(Bearer token + actor/role headers)-->  DSH bridge  -->  sessions
 *   DSH bridge  --(completion callback, Bearer token)-->  Canmao wake endpoint
 *
 * Access rules (defense in depth):
 *   1. Every /v1 request needs the shared token (config.token or tokenFile).
 *   2. The caller must present x-canmao-role: master | admin and a non-empty
 *      x-canmao-actor. Canmao enforces the real QQ identity; DSH additionally
 *      refuses anything that does not claim master/admin, and an optional
 *      allowedActors allowlist can pin the exact Canmao openids.
 *
 * The plugin only uses ctx services (no @deepseek-ai imports), so it resolves
 * from a linked workspace bundle. The token file is read on every request so
 * rotating it does not need a plugin reload.
 */

import { createServer } from 'node:http'
import {
  existsSync, mkdirSync, readFileSync, renameSync, writeFileSync,
} from 'node:fs'
import { randomBytes, randomUUID, timingSafeEqual } from 'node:crypto'
import { dirname, join, resolve } from 'node:path'
import { homedir } from 'node:os'
import { fileURLToPath } from 'node:url'

export const name = 'canmao-bridge'
export const inject = ['agents', 'sessions', 'sessionController', 'llm']

const VERSION = '1.0.0'
const PACKAGE_DIR = dirname(fileURLToPath(import.meta.url))
const MAX_BODY_BYTES = 1024 * 1024
const WAKE_OUTPUT_MAX_CHARS = 8000
const MAX_WATCHED = 500

const KNOWN_EFFORT_RANK = {
  none: 0, off: 0, minimal: 1, low: 2, medium: 3, high: 4, xhigh: 5, max: 6,
}

function normalizeConfig(raw) {
  const cfg = raw && typeof raw === 'object' ? raw : {}
  const dshHome = process.env.DSH_HOME || join(homedir(), '.dsh')
  const defaultTokenFile = resolve(PACKAGE_DIR, '..', '..', 'data', 'dsh-bridge', 'token')
  const tokenFile = String(cfg.tokenFile || cfg.token_file || '').trim() || defaultTokenFile
  const port = Number(cfg.port)
  return {
    enabled: cfg.enabled !== false,
    host: String(cfg.host || '127.0.0.1').trim() || '127.0.0.1',
    port: Number.isInteger(port) && port > 0 && port < 65536 ? port : 39871,
    token: String(cfg.token || '').trim(),
    tokenFile,
    endpointFile: String(cfg.endpointFile || cfg.endpoint_file || '').trim()
      || join(dirname(tokenFile), 'endpoint.json'),
    stateFile: String(cfg.stateFile || cfg.state_file || '').trim()
      || join(dirname(tokenFile), 'state.json'),
    callbackUrl: String(cfg.callbackUrl || cfg.callback_url || '').trim(),
    callbackToken: String(cfg.callbackToken || cfg.callback_token || '').trim(),
    callbackTokenFile: String(cfg.callbackTokenFile || cfg.callback_token_file || '').trim(),
    defaultReasoningEffort: String(
      cfg.defaultReasoningEffort || cfg.default_reasoning_effort || 'max',
    ).trim().toLowerCase() || 'max',
    wakeAllSessions: cfg.wakeAllSessions === true || cfg.wake_all_sessions === true,
    wakeOnError: cfg.wakeOnError !== false && cfg.wake_on_error !== false,
    allowedActors: Array.isArray(cfg.allowedActors)
      ? cfg.allowedActors.map(value => String(value).trim()).filter(Boolean)
      : [],
    dshHome,
  }
}

function logInfo(logger, message) {
  try {
    if (logger && typeof logger.info === 'function') logger.info(message)
    else console.log(`[canmao-bridge] ${message}`)
  } catch { /* logging must never break the bridge */ }
}

function logWarn(logger, message) {
  try {
    if (logger && typeof logger.warn === 'function') logger.warn(message)
    else console.warn(`[canmao-bridge] ${message}`)
  } catch { /* logging must never break the bridge */ }
}

function readTokenFile(file) {
  try {
    const value = readFileSync(file, 'utf8').trim()
    return value || ''
  } catch (error) {
    if (error && error.code === 'ENOENT') return ''
    throw error
  }
}

/** Read a token file, creating it with a fresh random token when missing. */
function ensureTokenFile(file) {
  const existing = readTokenFile(file)
  if (existing) return existing
  mkdirSync(dirname(file), { recursive: true })
  const fresh = randomBytes(32).toString('hex')
  try {
    writeFileSync(file, `${fresh}\n`, { mode: 0o600, flag: 'wx' })
  } catch (error) {
    if (!error || error.code !== 'EEXIST') throw error
  }
  const value = readTokenFile(file)
  if (!value) throw new Error(`token file ${file} exists but is empty`)
  return value
}

function tokenEquals(provided, expected) {
  if (!provided || !expected) return false
  const a = Buffer.from(String(provided), 'utf8')
  const b = Buffer.from(String(expected), 'utf8')
  if (a.length !== b.length) return false
  return timingSafeEqual(a, b)
}

function bearerOf(req) {
  const header = req.headers && req.headers.authorization
  if (typeof header !== 'string') return ''
  const match = /^Bearer\s+(.+)$/i.exec(header.trim())
  return match ? match[1].trim() : ''
}

function sendJson(res, status, payload) {
  try {
    const body = JSON.stringify(payload)
    res.writeHead(status, {
      'content-type': 'application/json; charset=utf-8',
      'cache-control': 'no-store',
      'x-content-type-options': 'nosniff',
    })
    res.end(body)
  } catch { /* socket already closed */ }
}

function ok(res, data) {
  sendJson(res, 200, { ok: true, data })
}

function fail(res, status, code, message) {
  sendJson(res, status, { ok: false, error: { code, message } })
}

function httpError(status, code, message) {
  return Object.assign(new Error(message), { status, code })
}

function readJsonBody(req) {
  return new Promise((resolvePromise, reject) => {
    const chunks = []
    let bytes = 0
    let done = false
    const finish = (fn, value) => {
      if (done) return
      done = true
      fn(value)
    }
    req.on('data', chunk => {
      bytes += chunk.length
      if (bytes > MAX_BODY_BYTES) {
        finish(reject, httpError(413, 'request-too-large', 'request body is too large'))
        try { req.destroy() } catch { /* already gone */ }
        return
      }
      chunks.push(chunk)
    })
    req.on('end', () => {
      const text = Buffer.concat(chunks).toString('utf8').trim()
      if (!text) return finish(resolvePromise, {})
      try {
        const parsed = JSON.parse(text)
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
          return finish(reject, httpError(400, 'bad-request', 'request body must be a JSON object'))
        }
        finish(resolvePromise, parsed)
      } catch {
        finish(reject, httpError(400, 'bad-request', 'request body is not valid JSON'))
      }
    })
    req.on('error', error => finish(reject, error))
  })
}

function textOfMessage(message) {
  if (!message || !Array.isArray(message.content)) return ''
  return message.content
    .filter(block => block && block.type === 'text' && typeof block.text === 'string')
    .map(block => block.text)
    .join('\n')
    .trim()
}

function appendText(previous, next) {
  const a = String(previous || '').trim()
  const b = String(next || '').trim()
  if (!b) return a
  if (!a) return b
  if (a === b || a.endsWith(b)) return a
  if (b.includes(a)) return b
  return `${a}\n\n${b}`
}

function truncateText(text, max) {
  const value = String(text || '')
  if (value.length <= max) return value
  return `${value.slice(0, max)}\n…（已截断）`
}

function pickDefaultEffort(efforts, preferred) {
  if (!Array.isArray(efforts) || efforts.length === 0) return undefined
  if (preferred && efforts.includes(preferred)) return preferred
  if (efforts.includes('max')) return 'max'
  let best = efforts[efforts.length - 1]
  let bestRank = -1
  for (const effort of efforts) {
    const rank = KNOWN_EFFORT_RANK[effort]
    if (typeof rank === 'number' && rank > bestRank) {
      bestRank = rank
      best = effort
    }
  }
  return best
}

function lastTitleOf(session) {
  if (!session || typeof session.snapshotEvents !== 'function') return null
  try {
    const events = session.snapshotEvents()
    for (let index = events.length - 1; index >= 0; index--) {
      const event = events[index]
      if (event && event.type === 'session/title' && event.data && typeof event.data.title === 'string') {
        return event.data.title
      }
    }
  } catch { /* best effort */ }
  return null
}

function lastAssistantText(session) {
  if (!session || typeof session.snapshotEvents !== 'function') return ''
  try {
    const events = session.snapshotEvents()
    for (let index = events.length - 1; index >= 0; index--) {
      const event = events[index]
      if (!event || event.type !== 'assistant/message') continue
      const data = event.data || {}
      if (data.interrupted) continue
      const text = textOfMessage(data.message)
      if (text) return text
    }
  } catch { /* best effort */ }
  return ''
}

function writeAtomic(file, text) {
  mkdirSync(dirname(file), { recursive: true })
  const tmp = `${file}.${process.pid}.${randomBytes(4).toString('hex')}.tmp`
  writeFileSync(tmp, text, 'utf8')
  renameSync(tmp, file)
}

function sleep(ms) {
  return new Promise(resolvePromise => {
    const timer = setTimeout(resolvePromise, ms)
    timer.unref?.()
  })
}

export function apply(ctx, rawConfig) {
  const cfg = normalizeConfig(rawConfig)
  const logger = ctx.logger
  if (!cfg.enabled) {
    logInfo(logger, 'disabled by config')
    return
  }

  /** sessionId -> addedAt for sessions whose turns should wake Canmao. */
  const watched = new Map()
  /** sessionId -> { turn, text } for the in-flight assistant text of one turn. */
  const outputs = new Map()
  const timers = new Set()
  let closed = false
  let server = null
  let actualPort = 0
  let portAttempt = 0

  function loadState() {
    try {
      if (!existsSync(cfg.stateFile)) return
      const parsed = JSON.parse(readFileSync(cfg.stateFile, 'utf8'))
      const map = parsed && typeof parsed === 'object' && parsed.watched && typeof parsed.watched === 'object'
        ? parsed.watched
        : {}
      for (const [sessionId, addedAt] of Object.entries(map)) {
        if (typeof sessionId === 'string' && sessionId) watched.set(sessionId, Number(addedAt) || Date.now())
      }
    } catch (error) {
      logWarn(logger, `state file unreadable (${cfg.stateFile}): ${error?.message || error}`)
    }
  }

  function saveState() {
    try {
      const entries = [...watched.entries()]
        .sort((a, b) => b[1] - a[1])
        .slice(0, MAX_WATCHED)
      watched.clear()
      for (const [sessionId, addedAt] of entries) watched.set(sessionId, addedAt)
      const payload = { version: 1, watched: Object.fromEntries(entries) }
      writeAtomic(cfg.stateFile, JSON.stringify(payload, null, 2))
    } catch (error) {
      logWarn(logger, `state file write failed: ${error?.message || error}`)
    }
  }

  function setWatched(sessionId, enabled) {
    if (!sessionId) return
    if (enabled) {
      if (!watched.has(sessionId)) {
        watched.set(sessionId, Date.now())
        saveState()
      }
    } else if (watched.delete(sessionId)) {
      saveState()
    }
  }

  function apiToken() {
    if (cfg.token) return cfg.token
    return ensureTokenFile(cfg.tokenFile)
  }

  function wakeToken() {
    if (cfg.callbackToken) return cfg.callbackToken
    if (cfg.callbackTokenFile) return ensureTokenFile(cfg.callbackTokenFile)
    return apiToken()
  }

  function authorize(req) {
    let expected
    try {
      expected = apiToken()
    } catch (error) {
      logWarn(logger, `token unavailable: ${error?.message || error}`)
      return { ok: false, status: 503, code: 'token-unavailable', message: 'bridge token is unavailable' }
    }
    if (!tokenEquals(bearerOf(req), expected)) {
      return { ok: false, status: 401, code: 'unauthorized', message: 'missing or invalid bridge token' }
    }
    const actor = String(req.headers['x-canmao-actor'] || '').trim()
    const role = String(req.headers['x-canmao-role'] || '').trim().toLowerCase()
    if (!actor) {
      return { ok: false, status: 403, code: 'forbidden', message: 'x-canmao-actor is required' }
    }
    if (role !== 'master' && role !== 'admin') {
      return { ok: false, status: 403, code: 'forbidden', message: 'only master or admin callers may control DSH' }
    }
    if (cfg.allowedActors.length > 0 && !cfg.allowedActors.includes(actor)) {
      return { ok: false, status: 403, code: 'forbidden', message: 'caller is not in the allowedActors list' }
    }
    return { ok: true, actor, role }
  }

  async function resolveAgent(sessionId) {
    const live = ctx.agents.get(sessionId) || ctx.agents.get(`session-${sessionId}`)
    if (live) return live
    let result
    try {
      result = await ctx.sessionController.resolveAgent(sessionId)
    } catch (error) {
      throw httpError(404, 'session/not-found', error?.message || `session "${sessionId}" not found`)
    }
    if (result && result.agent) return result.agent
    const message = result && result.error && result.error.message
      ? result.error.message
      : `session "${sessionId}" not found`
    throw httpError(404, 'session/not-found', message)
  }

  function infoFromSummary(summary) {
    const values = summary.projections && summary.projections.values ? summary.projections.values : {}
    const selection = values.modelSelection || null
    const chosen = selection ? (selection.next || selection.lastUsed || null) : null
    const permission = values.permissions && typeof values.permissions.currentValue === 'string'
      ? values.permissions.currentValue
      : null
    const team = values.agentTeam && typeof values.agentTeam.enabled === 'boolean'
      ? values.agentTeam.enabled
      : null
    return {
      sessionId: summary.sessionId,
      title: typeof values.title === 'string' ? values.title : null,
      cwd: summary.cwd ?? null,
      running: Boolean(summary.running),
      active: Boolean(summary.agentAvailable),
      blank: Boolean(summary.blank),
      parentSessionId: summary.parentSessionId ?? null,
      origin: summary.origin ?? null,
      updatedAt: summary.updatedAt ?? 0,
      formatStatus: summary.formatStatus ?? null,
      model: chosen ? {
        provider: chosen.provider,
        model: chosen.model,
        reasoningEffort: chosen.reasoningEffort ?? null,
      } : null,
      teamEnabled: team,
      permissionPreset: permission,
    }
  }

  function enrichWithLive(info) {
    const agent = ctx.agents.get(info.sessionId)
    const session = ctx.sessions.get(info.sessionId)
    if (agent) {
      info.active = true
      info.running = agent.status === 'running'
      try {
        const current = agent.model && typeof agent.model.current === 'function' ? agent.model.current() : null
        if (current) {
          info.model = {
            provider: current.provider,
            model: current.model,
            reasoningEffort: current.reasoningEffort ?? null,
          }
        }
      } catch { /* keep projection value */ }
    }
    if (session) {
      const permissionPresets = typeof ctx.get === 'function' ? ctx.get('permissionPresets') : undefined
      if (permissionPresets && typeof permissionPresets.current === 'function') {
        try { info.permissionPreset = permissionPresets.current(session) } catch { /* keep */ }
      }
      const teams = typeof ctx.get === 'function' ? ctx.get('agentTeams') : undefined
      if (teams && agent && typeof teams.isEnabled === 'function') {
        try { info.teamEnabled = teams.isEnabled(agent) } catch { /* keep */ }
      }
      const title = lastTitleOf(session)
      if (title) info.title = title
    }
    return info
  }

  async function listSessionSummaries() {
    const controller = new AbortController()
    const result = await ctx.sessionController.list({}, controller.signal)
    return Array.isArray(result?.items) ? result.items : []
  }

  async function listSessions() {
    const summaries = await listSessionSummaries()
    const items = []
    for (const summary of summaries) {
      const info = enrichWithLive(infoFromSummary(summary))
      info.watched = watched.has(info.sessionId)
      items.push(info)
    }
    return { items, count: items.length }
  }

  async function sessionDetail(sessionId) {
    const summaries = await listSessionSummaries()
    const found = summaries.find(item => item.sessionId === sessionId)
    let info
    if (found) {
      info = infoFromSummary(found)
    } else {
      const agent = ctx.agents.get(sessionId)
      const session = ctx.sessions.get(sessionId)
      if (!agent && !session) throw httpError(404, 'session/not-found', `session "${sessionId}" not found`)
      info = {
        sessionId,
        title: session ? lastTitleOf(session) : null,
        cwd: session?.header?.cwd ?? null,
        running: agent?.status === 'running',
        active: Boolean(agent),
        blank: false,
        parentSessionId: session?.header?.parentSession ?? null,
        origin: session?.header?.origin ?? null,
        updatedAt: session?.header?.createdAt ?? 0,
        formatStatus: null,
        model: null,
        teamEnabled: null,
        permissionPreset: null,
      }
    }
    enrichWithLive(info)
    const session = ctx.sessions.get(sessionId)
    if (session) {
      info.output = lastAssistantText(session)
      info.seq = session.seq - 1
    }
    try {
      info.state = await ctx.sessionController.state({ sessionId }, new AbortController().signal)
    } catch {
      info.state = null
    }
    info.watched = watched.has(sessionId)
    return info
  }

  async function applyModel(agent, request, { forceModel = false } = {}) {
    const hasProvider = request.provider !== undefined && request.provider !== null && request.provider !== ''
    const hasModel = request.model !== undefined && request.model !== null && request.model !== ''
    const hasEffort = request.reasoningEffort !== undefined
    const wantsModel = forceModel || hasProvider || hasModel
    if (!wantsModel && !hasEffort) return null

    const current = agent.model && typeof agent.model.current === 'function' ? agent.model.current() : null
    let provider = hasProvider ? String(request.provider) : undefined
    let model = hasModel ? String(request.model) : undefined
    let catalog = null
    const getCatalog = async () => {
      if (catalog === null) catalog = await ctx.sessionController.modelCatalog()
      return catalog
    }
    if (wantsModel) {
      if (!provider && model) {
        const cat = await getCatalog()
        const hits = (cat.groups || []).filter(group =>
          (group.models || []).some(item => item.id === model))
        if (hits.length === 1) provider = hits[0].id
        else if (hits.length > 1) {
          throw httpError(400, 'bad-request',
            `model "${model}" exists in multiple providers (${hits.map(item => item.id).join(', ')}); specify provider`)
        }
      }
      if (!provider || !model) {
        const cat = await getCatalog()
        const fallback = cat.default || null
        provider = provider || current?.provider || fallback?.provider
        model = model || current?.model || fallback?.model
        if (provider && !model) {
          const group = (cat.groups || []).find(item => item.id === provider)
          const first = group?.models?.[0]?.id
          if (first) model = first
        }
      }
      if (!provider || !model) {
        throw httpError(400, 'model-unavailable', 'no model selected and DSH has no default model')
      }
    } else {
      provider = current?.provider
      model = current?.model
      if (!provider || !model) {
        throw httpError(400, 'model-unavailable', 'no current model selection; specify provider and model')
      }
    }

    let modelInfo = null
    try {
      modelInfo = await ctx.llm.resolveModelInfo(provider, model)
    } catch (error) {
      throw httpError(400, 'model-unavailable', error?.message || `model ${provider}/${model} is unavailable`)
    }
    const efforts = Array.isArray(modelInfo?.reasoning?.efforts)
      ? modelInfo.reasoning.efforts.map(item => item.id)
      : []

    let effort
    let explicitEffort = false
    if (hasEffort) {
      if (request.reasoningEffort === null || request.reasoningEffort === '') {
        effort = undefined
        explicitEffort = true
      } else {
        effort = String(request.reasoningEffort).trim().toLowerCase()
        explicitEffort = true
      }
    } else if (wantsModel) {
      effort = pickDefaultEffort(efforts, cfg.defaultReasoningEffort)
    }
    if (effort !== undefined) {
      if (efforts.length === 0) {
        if (explicitEffort) {
          throw httpError(400, 'bad-request', `model "${model}" does not support reasoning effort`)
        }
        effort = undefined
      } else if (!efforts.includes(effort)) {
        if (explicitEffort) {
          throw httpError(400, 'bad-request',
            `reasoning effort "${effort}" is not supported by "${model}"; available: ${efforts.join(', ')}`)
        }
        effort = pickDefaultEffort(efforts, cfg.defaultReasoningEffort)
      }
    }

    const selection = { provider, model, ...(effort === undefined ? {} : { reasoningEffort: effort }) }
    try {
      await ctx.llm.resolveCallConfig(selection)
    } catch (error) {
      throw httpError(400, 'model-unavailable', error?.message || 'model selection is not usable')
    }
    agent.model.select(selection)
    return { ...selection }
  }

  async function applyTeam(agent, request) {
    if (request.teamEnabled === undefined) return undefined
    const teams = typeof ctx.get === 'function' ? ctx.get('agentTeams') : undefined
    if (!teams || typeof teams.setEnabled !== 'function') {
      throw httpError(400, 'team-unavailable', 'agent teams service is unavailable in this deployment')
    }
    await teams.setEnabled(agent, Boolean(request.teamEnabled))
    return teams.isEnabled(agent)
  }

  function applyPermission(agent, session, request) {
    const preset = request.permissionPreset !== undefined ? request.permissionPreset : request.permission_preset
    const approvalPolicy = request.approvalPolicy !== undefined ? request.approvalPolicy : request.approval_policy
    let result
    if (preset !== undefined && preset !== null && preset !== '') {
      const permissionPresets = typeof ctx.get === 'function' ? ctx.get('permissionPresets') : undefined
      if (!permissionPresets || typeof permissionPresets.set !== 'function') {
        throw httpError(400, 'permission-unavailable', 'permission presets are unavailable in this deployment')
      }
      const target = String(preset).trim()
      if (target === 'custom') {
        throw httpError(400, 'bad-request', '"custom" is a derived state, not a switchable preset')
      }
      permissionPresets.set(session, target)
      result = permissionPresets.current(session)
    }
    if (approvalPolicy !== undefined && approvalPolicy !== null && approvalPolicy !== '') {
      const policy = String(approvalPolicy).trim().toLowerCase()
      if (policy !== 'ask' && policy !== 'never') {
        throw httpError(400, 'bad-request', 'approvalPolicy must be "ask" or "never"')
      }
      const approval = typeof ctx.get === 'function' ? ctx.get('approval') : undefined
      if (!approval || typeof approval.setPolicy !== 'function') {
        throw httpError(400, 'permission-unavailable', 'approval service is unavailable in this deployment')
      }
      approval.setPolicy(agent, policy)
      const permissionPresets = typeof ctx.get === 'function' ? ctx.get('permissionPresets') : undefined
      result = permissionPresets && typeof permissionPresets.current === 'function'
        ? permissionPresets.current(session)
        : policy
    }
    return result
  }

  async function applyControl(agent, session, body) {
    const warnings = []
    let model = null
    if (body.provider !== undefined || body.model !== undefined || body.reasoningEffort !== undefined) {
      try {
        model = await applyModel(agent, body)
      } catch (error) {
        warnings.push(`model: ${error?.message || error}`)
      }
    }
    let teamEnabled
    try {
      teamEnabled = await applyTeam(agent, body)
    } catch (error) {
      warnings.push(`team: ${error?.message || error}`)
    }
    let permissionPreset
    try {
      permissionPreset = applyPermission(agent, session, body)
    } catch (error) {
      warnings.push(`permission: ${error?.message || error}`)
    }
    return { model, teamEnabled, permissionPreset, warnings }
  }

  async function controlSession(sessionId, body) {
    const agent = await resolveAgent(sessionId)
    const session = agent.session || ctx.sessions.get(sessionId)
    if (!session) throw httpError(404, 'session/not-found', `session "${sessionId}" has no live session`)
    const applied = await applyControl(agent, session, body)
    if (body.title !== undefined && body.title !== null && String(body.title).trim()) {
      try {
        await ctx.sessionController.rename({ sessionId, title: String(body.title).trim() })
      } catch (error) {
        applied.warnings.push(`title: ${error?.message || error}`)
      }
    }
    if (applied.warnings.length > 0) {
      throw httpError(400, 'control-failed', applied.warnings.join('; '))
    }
    if (body.watch === false) setWatched(sessionId, false)
    else setWatched(sessionId, true)
    const detail = await sessionDetail(sessionId)
    detail.applied = applied
    return detail
  }

  async function promptSession(sessionId, body) {
    const text = typeof body.text === 'string' ? body.text : ''
    if (!text.trim()) throw httpError(400, 'bad-request', 'text is required')
    const mode = body.mode === 'steer' ? 'steer' : 'queue'
    const agent = await resolveAgent(sessionId)
    const warnings = []
    try {
      if (!agent.model.current()) await applyModel(agent, body, { forceModel: true })
    } catch (error) {
      warnings.push(`model: ${error?.message || error}`)
    }
    await ctx.sessionController.prompt({
      requestId: randomUUID(),
      sessionId,
      mode,
      content: [{ type: 'text', text }],
    }, new AbortController().signal)
    if (body.watch !== false) setWatched(sessionId, true)
    return { accepted: true, sessionId, mode, warnings }
  }

  async function cancelSession(sessionId) {
    await ctx.sessionController.cancel({ sessionId })
    return { accepted: true, sessionId }
  }

  async function waitSession(sessionId, body) {
    const agent = await resolveAgent(sessionId)
    const requested = Number(body.timeoutMs ?? body.timeout_ms)
    const timeoutMs = Number.isFinite(requested) && requested > 0
      ? Math.min(Math.max(Math.floor(requested), 1000), 300000)
      : 30000
    let timedOut = false
    let timer = null
    try {
      await Promise.race([
        agent.whenIdle().then(() => undefined),
        new Promise(resolvePromise => {
          timer = setTimeout(() => {
            timedOut = true
            resolvePromise(undefined)
          }, timeoutMs)
          timer.unref?.()
        }),
      ])
    } finally {
      if (timer) clearTimeout(timer)
    }
    const session = agent.session || ctx.sessions.get(sessionId)
    return {
      sessionId,
      idle: !timedOut && agent.status === 'idle',
      running: agent.status === 'running',
      timedOut,
      output: session ? lastAssistantText(session) : '',
      seq: session ? session.seq - 1 : null,
    }
  }

  async function createSession(body) {
    const request = {}
    if (typeof body.sessionId === 'string' && body.sessionId) request.sessionId = body.sessionId
    if (typeof body.workspaceId === 'string' && body.workspaceId) request.workspaceId = body.workspaceId
    else if (typeof body.cwd === 'string' && body.cwd) request.cwd = body.cwd
    if (typeof body.agentPreset === 'string' && body.agentPreset) request.agentPreset = body.agentPreset
    const created = await ctx.sessionController.create(request)
    const sessionId = created.sessionId
    const agent = await resolveAgent(sessionId)
    const session = agent.session
    const warnings = []
    let model = null
    try {
      model = await applyModel(agent, body, { forceModel: true })
    } catch (error) {
      warnings.push(`model: ${error?.message || error}`)
    }
    let teamEnabled
    try {
      teamEnabled = await applyTeam(agent, body)
    } catch (error) {
      warnings.push(`team: ${error?.message || error}`)
    }
    let permissionPreset
    try {
      permissionPreset = applyPermission(agent, session, body)
    } catch (error) {
      warnings.push(`permission: ${error?.message || error}`)
    }
    if (typeof body.title === 'string' && body.title.trim()) {
      try {
        await ctx.sessionController.rename({ sessionId, title: body.title.trim() })
      } catch (error) {
        warnings.push(`title: ${error?.message || error}`)
      }
    }
    if (body.watch !== false) setWatched(sessionId, true)
    if (typeof body.prompt === 'string' && body.prompt.trim()) {
      try {
        await promptSession(sessionId, { text: body.prompt, mode: body.mode, watch: body.watch })
      } catch (error) {
        warnings.push(`prompt: ${error?.message || error}`)
      }
    }
    const detail = await sessionDetail(sessionId)
    detail.applied = { model, teamEnabled, permissionPreset, warnings }
    return detail
  }

  async function listModels() {
    const catalog = await ctx.sessionController.modelCatalog()
    return {
      default: catalog.default || null,
      groups: (catalog.groups || []).map(group => ({
        id: group.id,
        name: group.name,
        models: (group.models || []).map(model => ({
          id: model.id,
          name: model.name,
          description: model.description ?? null,
          reasoning: model.reasoning
            ? {
                defaultEffort: model.reasoning.defaultEffort ?? null,
                efforts: (model.reasoning.efforts || []).map(effort => ({
                  id: effort.id,
                  name: effort.name,
                })),
              }
            : null,
        })),
      })),
      failures: catalog.failures || [],
    }
  }

  function scheduleWake(session, data, text) {
    const sid = session.id
    const timer = setTimeout(() => {
      timers.delete(timer)
      if (closed) return
      try {
        const agent = ctx.agents.get(sid)
        if (agent) {
          const pending = (agent.inbox?.nextTurn?.length || 0) + (agent.inbox?.nextStep?.length || 0)
          if (agent.status === 'running' || pending > 0) return
        }
        const status = data.reason?.kind || 'unknown'
        const payload = {
          event: 'dsh.task.completed',
          version: 1,
          sessionId: sid,
          title: lastTitleOf(session),
          cwd: session.header?.cwd ?? null,
          status,
          reason: data.reason ?? null,
          turn: data.turn ?? null,
          output: truncateText(text, WAKE_OUTPUT_MAX_CHARS),
          at: Date.now(),
        }
        void postWake(payload)
      } catch (error) {
        logWarn(logger, `wake scheduling failed: ${error?.message || error}`)
      }
    }, 150)
    timer.unref?.()
    timers.add(timer)
  }

  async function postWake(payload) {
    if (!cfg.callbackUrl || closed) return
    let token
    try {
      token = wakeToken()
    } catch (error) {
      logWarn(logger, `wake token unavailable: ${error?.message || error}`)
      return
    }
    for (let attempt = 1; attempt <= 3; attempt++) {
      if (closed) return
      try {
        const response = await fetch(cfg.callbackUrl, {
          method: 'POST',
          headers: {
            'content-type': 'application/json',
            authorization: `Bearer ${token}`,
            'x-dsh-bridge': 'canmao-bridge',
          },
          body: JSON.stringify(payload),
          signal: AbortSignal.timeout(10000),
        })
        if (response.ok) {
          logInfo(logger, `wake delivered session=${payload.sessionId} turn=${payload.turn} status=${payload.status}`)
          return
        }
        logWarn(logger, `wake callback HTTP ${response.status} (attempt ${attempt}/3)`)
      } catch (error) {
        logWarn(logger, `wake callback failed (attempt ${attempt}/3): ${error?.message || error}`)
      }
      await sleep(attempt * 1000)
    }
  }

  function onSessionEvent(session, event) {
    try {
      if (!session || !event) return
      const sid = session.id
      if (event.type === 'assistant/message') {
        const data = event.data || {}
        if (data.interrupted) return
        const text = textOfMessage(data.message)
        if (!text) return
        const current = outputs.get(sid)
        if (current && current.turn === data.turn) current.text = appendText(current.text, text)
        else outputs.set(sid, { turn: data.turn, text })
        return
      }
      if (event.type !== 'turn/end') return
      const data = event.data || {}
      const accumulated = outputs.get(sid)
      outputs.delete(sid)
      const text = accumulated && accumulated.turn === data.turn
        ? accumulated.text
        : lastAssistantText(session)
      const status = data.reason?.kind || 'unknown'
      const shouldWake = cfg.callbackUrl && (watched.has(sid) || cfg.wakeAllSessions)
      if (!shouldWake) return
      if (session.header?.origin === 'subagent') return
      if (status !== 'completed' && !cfg.wakeOnError) return
      scheduleWake(session, data, text)
    } catch (error) {
      logWarn(logger, `session/event handler failed: ${error?.message || error}`)
    }
  }

  async function handleRequest(req, res) {
    let url
    try {
      url = new URL(req.url || '/', 'http://127.0.0.1')
    } catch {
      return fail(res, 400, 'bad-request', 'invalid URL')
    }
    const method = String(req.method || 'GET').toUpperCase()
    const path = url.pathname
    if (!path.startsWith('/v1/')) return fail(res, 404, 'not-found', 'not found')

    const auth = authorize(req)
    if (!auth.ok) return fail(res, auth.status, auth.code, auth.message)

    try {
      if (method === 'GET' && path === '/v1/health') {
        return ok(res, { plugin: 'canmao-bridge', version: VERSION, time: Date.now() })
      }
      if (method === 'GET' && path === '/v1/models') {
        return ok(res, await listModels())
      }
      if (method === 'GET' && path === '/v1/sessions') {
        return ok(res, await listSessions())
      }
      if (method === 'POST' && path === '/v1/sessions') {
        const body = await readJsonBody(req)
        return ok(res, await createSession(body))
      }
      const match = /^\/v1\/sessions\/([^/]+)(?:\/([a-z]+))?$/.exec(path)
      if (match) {
        const sessionId = decodeURIComponent(match[1])
        const action = match[2] || ''
        if (method === 'GET' && action === '') {
          return ok(res, await sessionDetail(sessionId))
        }
        if (method === 'POST' && action === 'control') {
          const body = await readJsonBody(req)
          return ok(res, await controlSession(sessionId, body))
        }
        if (method === 'POST' && action === 'prompt') {
          const body = await readJsonBody(req)
          return ok(res, await promptSession(sessionId, body))
        }
        if (method === 'POST' && action === 'cancel') {
          return ok(res, await cancelSession(sessionId))
        }
        if (method === 'POST' && action === 'watch') {
          const body = await readJsonBody(req)
          setWatched(sessionId, body.enabled !== false)
          return ok(res, { sessionId, watched: watched.has(sessionId) })
        }
        if (method === 'POST' && action === 'wait') {
          const body = await readJsonBody(req)
          return ok(res, await waitSession(sessionId, body))
        }
      }
      return fail(res, 404, 'not-found', `no route ${method} ${path}`)
    } catch (error) {
      const status = Number(error?.status) || (error?.code === 'session/not-found' ? 404 : 400)
      return fail(res, status, error?.code || 'bad-request', error?.message || String(error))
    }
  }

  function writeEndpointFile() {
    try {
      writeAtomic(cfg.endpointFile, JSON.stringify({
        plugin: 'canmao-bridge',
        version: VERSION,
        url: `http://${cfg.host}:${actualPort}`,
        host: cfg.host,
        port: actualPort,
        updatedAt: Date.now(),
      }, null, 2))
    } catch (error) {
      logWarn(logger, `endpoint file write failed (${cfg.endpointFile}): ${error?.message || error}`)
    }
  }

  function listenAt(port) {
    const candidate = createServer((req, res) => {
      handleRequest(req, res).catch(error => {
        logWarn(logger, `request failed: ${error?.message || error}`)
        try { fail(res, 500, 'internal', 'bridge request failed') } catch { /* closed */ }
      })
    })
    candidate.on('error', error => {
      if (error && error.code === 'EADDRINUSE' && portAttempt < 10) {
        portAttempt += 1
        logWarn(logger, `port ${port} in use, trying ${port + portAttempt}`)
        try { candidate.close() } catch { /* not listening */ }
        listenAt(cfg.port + portAttempt)
        return
      }
      logWarn(logger, `bridge server error: ${error?.message || error}`)
    })
    candidate.listen(port, cfg.host, () => {
      if (closed) {
        try { candidate.close() } catch { /* already closing */ }
        return
      }
      server = candidate
      actualPort = candidate.address() && typeof candidate.address() === 'object'
        ? candidate.address().port
        : port
      writeEndpointFile()
      logInfo(logger, `listening on http://${cfg.host}:${actualPort} (token source: ${cfg.token ? 'config.token' : cfg.tokenFile})`)
    })
  }

  function startServer() {
    try {
      apiToken()
    } catch (error) {
      logWarn(logger, `bridge not started: ${error?.message || error}`)
      return
    }
    listenAt(cfg.port)
  }

  loadState()
  ctx.effect(() => {
    const offSession = ctx.on('session/event', onSessionEvent)
    startServer()
    return () => {
      closed = true
      try { if (typeof offSession === 'function') offSession() } catch { /* already off */ }
      for (const timer of timers) clearTimeout(timer)
      timers.clear()
      outputs.clear()
      try { server?.close() } catch { /* already closed */ }
      server = null
    }
  })
}

export default { name, inject, apply }
