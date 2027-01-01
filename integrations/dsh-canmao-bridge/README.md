# dsh-canmao-bridge

DSH Host-only bundle. It exposes a loopback HTTP bridge that lets Canmao (the QQ bot) control DSH task sessions one-way and wake Canmao when a task turn finishes.

## Access control

- Every `/v1/*` request requires `Authorization: Bearer <token>`. The token comes from `config.token` or `config.tokenFile` (read on each request; created with a random value when missing).
- The request must also carry `X-Canmao-Actor: <canmao user id>` and `X-Canmao-Role: master | admin`. Anything else is refused with 403. Canmao computes the real role from its own authority ladder; DSH additionally refuses callers that do not claim master/admin.
- Optional `config.allowedActors` pins the exact Canmao user ids allowed to call.
- The server listens on `127.0.0.1` by default. Changing `host` exposes the token-protected API on that interface.

## Config

```yaml
- insert:
    - id: canmao-bridge
      name: dsh-canmao-bridge
      config:
        enabled: true
        host: 127.0.0.1
        port: 39871
        tokenFile: ''                 # default: <package>/../../data/dsh-bridge/token
        endpointFile: ''              # default: endpoint.json beside the token file
        stateFile: ''                 # default: state.json beside the token file
        callbackUrl: http://127.0.0.1:39872/v1/dsh/wake
        callbackTokenFile: ''         # default: same as tokenFile
        defaultReasoningEffort: max   # used when a model is selected without an explicit effort
        wakeAllSessions: false        # false: only sessions touched by Canmao wake Canmao
        wakeOnError: true             # also wake on error/aborted turns
        allowedActors: []
```

When the configured port is busy the plugin tries the next 10 ports and writes the actual URL to `endpointFile`; Canmao reads that file before falling back to its configured `dsh_url`.

## HTTP API

All responses use `{ "ok": true, "data": ... }` or `{ "ok": false, "error": { "code", "message" } }`.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/v1/health` | plugin/version check |
| GET | `/v1/models` | DSH model catalog with reasoning efforts |
| GET | `/v1/sessions` | list every DSH session with model, effort, team mode, permission preset and run state |
| POST | `/v1/sessions` | create a session (`cwd`/`workspaceId`, `agentPreset`, `title`, `provider`, `model`, `reasoningEffort`, `teamEnabled`, `permissionPreset`, `prompt`, `watch`) |
| GET | `/v1/sessions/:id` | one session's detail, last assistant output and state |
| POST | `/v1/sessions/:id/control` | change `provider`/`model`/`reasoningEffort`, `teamEnabled`, `permissionPreset`, `approvalPolicy`, `title`, `watch` |
| POST | `/v1/sessions/:id/prompt` | `{ "text": "...", "mode": "queue" \| "steer" }` |
| POST | `/v1/sessions/:id/cancel` | cancel the active turn (keeps pending inbox) |
| POST | `/v1/sessions/:id/watch` | `{ "enabled": true \| false }` toggle wake tracking |
| POST | `/v1/sessions/:id/wait` | wait for idle up to `timeoutMs` and return the last assistant output |

Model selection semantics: when a control request names a model/provider without `reasoningEffort`, the bridge applies `defaultReasoningEffort` (`max`) when the model supports it, otherwise the highest effort the model advertises. Passing `reasoningEffort: null` explicitly omits an effort. Unknown efforts are rejected with the available list. Every model is validated through `ctx.llm.resolveCallConfig` before `agent.model.select()`.

Creating a session through the bridge always applies the default model and max effort unless a model or effort is given. Sessions created, prompted or controlled through the bridge are marked watched.

## Completion wake-up

On `session/event` `turn/end`, watched sessions (or all non-subagent sessions with `wakeAllSessions`) schedule a callback to `callbackUrl` with:

```json
{
  "event": "dsh.task.completed",
  "version": 1,
  "sessionId": "...",
  "title": "...",
  "cwd": "...",
  "status": "completed",
  "reason": { "kind": "completed" },
  "turn": 3,
  "output": "final assistant text (max 8000 chars)",
  "at": 1700000000000
}
```

The callback uses `Authorization: Bearer <wake token>` and is retried up to 3 times. It is skipped while the session still has queued work; the last turn of the task delivers it. Canmao's `/v1/dsh/wake` endpoint answers immediately and wakes the owning Canmao session in the background.

## Notes

- Subagent sessions (`origin: "subagent"`) never wake Canmao.
- Team mode can only be switched on a root session; DSH returns `TEAM_LEAD_REQUIRED` for descendants, which the bridge surfaces as a warning/error.
- `permissionPreset` switches the preset through `ctx.permissionPresets.set()` (sandbox + approval together). `approvalPolicy` alone uses `ctx.approval.setPolicy()`.
- Turning off this plugin row stops the HTTP listener and the `session/event` observer; no DSH session data is modified by the plugin itself.
