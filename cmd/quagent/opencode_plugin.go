package main

// opencodeProxyPlugin は opencode のプラグイン本体。
// provider の baseURL を quagent の認証プロキシへ差し替え、あわせて
// opencode 本体のファイル系ツール (read/edit/write/patch/grep/glob/list) に
// 対する機密パス・書き込み先フィルターを実行前/実行後フックで強制する。
// 保護パスの定義は internal/sandbox.ProtectedPathsSpec が単一の出所で、
// 起動時に /etc/quagent/protected-paths.json を読む。読めなければ fail closed。
const opencodeProxyPlugin = `import { Plugin } from "@opencode/plugin"
import { lstatSync, readFileSync, readlinkSync } from "node:fs"
import { isAbsolute, join, normalize } from "node:path"

type Options = { baseURLs?: Record<string, string>; eventsURL?: string; eventsToken?: string }

type ProtectedRule = {
  base: string
  var?: string
  fallback?: string
  rel?: string
  suffix?: string
  dir?: boolean
}

type ProtectedSpec = {
  version: number
  home: string
  rules: ProtectedRule[]
  write_roots: string[]
  proc_sensitive: string[]
}

type FilterConfig = {
  home: string
  paths: string[]
  writeRoots: string[]
  procSensitive: string[]
}

const PROTECTED_PATHS_FILE = "/etc/quagent/protected-paths.json"
const READ_TOOLS = new Set(["read"])
const WRITE_TOOLS = new Set(["write", "edit"])
const PATCH_TOOLS = new Set(["patch", "apply_patch"])
const SEARCH_TOOLS = new Set(["grep", "glob"])
const SAFE_TOOLS = new Set([
  "shell", "bash", "execute", "task", "subagent", "webfetch", "websearch",
  "codesearch", "question", "todo", "todowrite", "todoread", "skill", "invalid",
])
const PATH_KEY_RE = /^(?:path|paths|file|files|filepath|file_path|filename|directory|directories|dir|cwd|workdir|workingdirectory|target|targets|source|sources|src|dest|destination|destinations|move|moveto)$/i

function cleanPath(p: string): string {
  const n = normalize(p)
  return n.length > 1 && n.endsWith("/") ? n.slice(0, -1) : n
}

function canonicalOne(p: string): string {
  const raw = p
  const initial = raw.startsWith("/") ? raw.split("/").filter((x) => x.length > 0) : []
  if (initial.length === 0) return cleanPath(raw)
  let parts = initial
  let stack: string[] = []
  let symlinks = 0
  for (let i = 0; i < parts.length; ) {
    const part = parts[i++]
    if (part === ".") continue
    if (part === "..") {
      stack.pop()
      continue
    }
    const cur = "/" + stack.concat(part).join("/")
    let st: any
    try {
      st = lstatSync(cur)
    } catch (e: any) {
      if (e && (e.code === "ENOENT" || e.code === "ENOTDIR")) {
        stack.push(part)
        continue
      }
      return cleanPath(raw)
    }
    if (st.isSymbolicLink()) {
      if (++symlinks > 64) return cleanPath(raw)
      let target = ""
      try {
        target = readlinkSync(cur)
      } catch {
        return cleanPath(raw)
      }
      if (target.startsWith("/")) stack = []
      const targetParts = target.split("/").filter((x) => x.length > 0)
      parts = targetParts.concat(parts.slice(i))
      i = 0
      continue
    }
    stack.push(part)
  }
  return cleanPath("/" + stack.join("/"))
}

function within(p: string, base: string): boolean {
  if (p === base) return true
  const b = base.endsWith("/") ? base.slice(0, -1) : base
  return p.startsWith(b + "/")
}

function rulePath(spec: ProtectedSpec, r: ProtectedRule, home: string): string | undefined {
  let base = ""
  if (r.base === "home") {
    base = home
  } else if (r.base === "env" && r.var) {
    const v = process.env[r.var]
    if (v) {
      base = isAbsolute(v) ? v : join(home, v.replace(/^\/+/, ""))
    } else if (r.fallback) {
      base = join(home, r.fallback.replace(/^\/+/, ""))
    } else {
      return undefined
    }
  } else {
    return undefined
  }
  if (r.rel) base = join(base, r.rel)
  if (r.suffix) base = base + r.suffix
  return cleanPath(base)
}

function loadConfig(): FilterConfig {
  const spec = JSON.parse(readFileSync(PROTECTED_PATHS_FILE, "utf8")) as ProtectedSpec
  if (!spec || spec.version !== 1 || !spec.home || !Array.isArray(spec.rules)) {
    throw new Error("保護パス定義の形式が不正")
  }
  const home = spec.home
  const paths = new Set<string>()
  for (const rule of spec.rules) {
    const p = rulePath(spec, rule, home)
    if (!p) continue
    paths.add(p)
    paths.add(canonicalOne(p))
  }
  const writeRoots = (spec.write_roots ?? ["/work", "/tmp", "/var/tmp", "/dev/shm"]).map(cleanPath)
  return {
    home: cleanPath(home),
    paths: Array.from(paths),
    writeRoots,
    procSensitive: spec.proc_sensitive ?? ["environ", "mem", "fd", "root"],
  }
}

function baseDirs(): string[] {
  const out = ["/work", process.cwd()].filter((p) => typeof p === "string" && p.length > 0)
  return Array.from(new Set(out.map(cleanPath)))
}

function resolveCandidates(input: string, cfg: FilterConfig): string[] {
  let p = input.trim()
  if (p === "~") p = cfg.home
  else if (p.startsWith("~/")) p = join(cfg.home, p.slice(2))
  if (isAbsolute(p)) {
    return Array.from(new Set([canonicalOne(p), canonicalOne(normalize(p))]))
  }
  const out: string[] = []
  for (const base of baseDirs()) {
    const raw = base.replace(/\/+$/, "") + "/" + p
    out.push(canonicalOne(raw))
    out.push(canonicalOne(normalize(raw)))
  }
  return Array.from(new Set(out))
}

function procSensitive(p: string, cfg: FilterConfig): boolean {
  const m = p.match(/^\/proc\/(?:self|thread-self|\d+)\/([^/]+)(?:\/|$)/)
  return !!(m && cfg.procSensitive.includes(m[1]))
}

function isProtected(p: string, cfg: FilterConfig): boolean {
  if (procSensitive(p, cfg)) return true
  for (const base of cfg.paths) {
    if (within(p, base)) return true
  }
  return false
}

function isAncestorOfProtected(root: string, cfg: FilterConfig): boolean {
  if (root === "/" || root === "/proc" || root === "/proc/self" || root === "/proc/thread-self") return true
  if (root.startsWith("/proc/")) return true
  for (const base of cfg.paths) {
    if (within(base, root)) return true
  }
  return false
}

function writeAllowed(p: string, cfg: FilterConfig): boolean {
  for (const root of cfg.writeRoots) {
    if (within(p, root)) return true
  }
  return false
}

function inputPath(input: any): string | undefined {
  const v = input?.path ?? input?.filePath ?? input?.file_path
  return typeof v === "string" ? v : undefined
}

function throwIfProtected(candidates: string[], cfg: FilterConfig, label: string) {
  for (const p of candidates) {
    if (isProtected(p, cfg)) {
      throw new Error("quagent filter: " + label + " は保護パスのため拒否: " + p)
    }
  }
}

function checkRead(input: any, cfg: FilterConfig, label: string) {
  const p = inputPath(input)
  if (!p) throw new Error("quagent filter: " + label + " のパスが無い")
  throwIfProtected(resolveCandidates(p, cfg), cfg, label)
}

function checkList(input: any, cfg: FilterConfig) {
  const p = inputPath(input) ?? "/work"
  const candidates = resolveCandidates(p, cfg)
  throwIfProtected(candidates, cfg, "list")
  for (const c of candidates) {
    if (isAncestorOfProtected(c, cfg)) {
      throw new Error("quagent filter: list のルートが保護パスの祖先のため拒否: " + c)
    }
  }
}

function checkSearch(input: any, cfg: FilterConfig, label: string) {
  const p = inputPath(input) ?? "/work"
  const candidates = resolveCandidates(p, cfg)
  throwIfProtected(candidates, cfg, label)
  for (const c of candidates) {
    if (isAncestorOfProtected(c, cfg)) {
      throw new Error("quagent filter: " + label + " の検索ルートが保護パスの祖先のため拒否: " + c)
    }
  }
}

function checkWritePath(path: string, cfg: FilterConfig, label: string) {
  const candidates = resolveCandidates(path, cfg)
  throwIfProtected(candidates, cfg, label)
  for (const p of candidates) {
    if (!writeAllowed(p, cfg)) {
      throw new Error("quagent filter: " + label + " の書き込み先が許可領域外: " + p)
    }
  }
}

function checkWrite(input: any, cfg: FilterConfig, label: string) {
  const p = inputPath(input)
  if (!p) throw new Error("quagent filter: " + label + " のパスが無い")
  checkWritePath(p, cfg, label)
}

function patchPaths(text: string): string[] {
  const out: string[] = []
  for (const line of text.split(/\r?\n/)) {
    let m = line.match(/^\*\*\* (?:Add|Update|Delete) File:\s*(.+?)\s*$/)
    if (m) out.push(m[1])
    m = line.match(/^\*\*\* Move to:\s*(.+?)\s*$/)
    if (m) out.push(m[1])
  }
  return out
}

function checkPatch(input: any, cfg: FilterConfig) {
  const text = input?.patchText ?? input?.patch
  if (typeof text !== "string" || text.length === 0) {
    throw new Error("quagent filter: patchText が無い")
  }
  const paths = patchPaths(text)
  if (paths.length === 0) throw new Error("quagent filter: patch に対象ファイルが無い")
  for (const p of paths) checkWritePath(p, cfg, "patch")
}

function hasPathKey(v: any, depth: number): boolean {
  if (depth > 10 || v === null || v === undefined) return false
  if (Array.isArray(v)) {
    for (const x of v) if (hasPathKey(x, depth + 1)) return true
    return false
  }
  if (typeof v === "object") {
    for (const [k, val] of Object.entries(v)) {
      if (PATH_KEY_RE.test(k) && (typeof val === "string" || Array.isArray(val))) return true
      if (hasPathKey(val, depth + 1)) return true
    }
  }
  return false
}

function resultPathDangerous(v: string, cfg: FilterConfig): boolean {
  if (typeof v !== "string" || v.length === 0 || v.length > 4096 || v.includes("\n")) return false
  if (!v.startsWith("/") && !v.startsWith("~/") && !v.startsWith("../") && !v.startsWith("./")) return false
  const candidates = resolveCandidates(v, cfg)
  for (const p of candidates) if (isProtected(p, cfg)) return true
  return false
}

const DROP = Symbol("drop")

function sanitizeResult(value: any, cfg: FilterConfig, depth: number): any {
  if (depth > 12 || value === null || value === undefined) return value
  if (Array.isArray(value)) {
    const out: any[] = []
    for (const item of value) {
      if (typeof item === "string" && resultPathDangerous(item, cfg)) continue
      const s = sanitizeResult(item, cfg, depth + 1)
      if (s !== DROP) out.push(s)
    }
    return out
  }
  if (typeof value === "object") {
    const out: any = {}
    for (const [k, v] of Object.entries(value)) {
      if (PATH_KEY_RE.test(k) && typeof v === "string" && resultPathDangerous(v, cfg)) continue
      const s = sanitizeResult(v, cfg, depth + 1)
      if (s !== DROP) out[k] = s
    }
    return out
  }
  return value
}

function checkTool(name: string, input: any, cfg: FilterConfig) {
  const inp = input && typeof input === "object" ? input : {}
  if (READ_TOOLS.has(name)) return checkRead(inp, cfg, name)
  if (name === "list") return checkList(inp, cfg)
  if (WRITE_TOOLS.has(name)) return checkWrite(inp, cfg, name)
  if (PATCH_TOOLS.has(name)) return checkPatch(inp, cfg)
  if (SEARCH_TOOLS.has(name)) return checkSearch(inp, cfg, name)
  if (SAFE_TOOLS.has(name)) return
  if (hasPathKey(inp, 0)) {
    throw new Error("quagent filter: 未登録ツール " + name + " のパス指定は許可されていない")
  }
}

export default Plugin.define({
  id: "quagent.proxy",
  async setup(ctx) {
    const opts = (ctx.options as Options) ?? {}
    const baseURLs = opts.baseURLs ?? {}
    await ctx.provider.transform((editor) => {
      for (const [id, baseURL] of Object.entries(baseURLs)) {
        const provider = editor.get(id)
        if (!provider) continue
        editor.update(id, (p) => {
          p.settings = { ...p.settings, baseURL }
        })
        for (const modelID of provider.models.keys()) {
          editor.models.update(id, modelID, (model) => {
            model.settings = { ...model.settings, baseURL }
          })
        }
      }
    })

    let cfg: FilterConfig | undefined
    let loadError: string | undefined
    try {
      cfg = loadConfig()
    } catch (e: any) {
      loadError = e instanceof Error ? e.message : String(e)
    }

    await ctx.tool.hook("execute.before", async (event: any) => {
      if (!cfg) throw new Error("quagent filter: 保護パス定義を読めないため拒否: " + (loadError ?? "unknown"))
      const name = typeof event?.tool === "string" ? event.tool : String(event?.tool ?? "")
      try {
        checkTool(name, event?.input, cfg)
      } catch (e: any) {
        if (e instanceof Error) throw e
        throw new Error("quagent filter: " + String(e))
      }
    })

    await ctx.tool.hook("execute.after", async (event: any) => {
      if (!cfg || loadError) return
      const name = typeof event?.tool === "string" ? event.tool : String(event?.tool ?? "")
      if (!SEARCH_TOOLS.has(name) && name !== "list" && !READ_TOOLS.has(name)) return
      if (event?.status === "completed" && event.result !== undefined) {
        event.result = sanitizeResult(event.result, cfg, 0)
      }
    })

    const eventsURL = opts.eventsURL ?? ""
    const eventsToken = opts.eventsToken ?? ""
    const events = (ctx as any).event
    if (eventsURL && eventsToken && events && typeof events.subscribe === "function") {
      const clipText = (v: any, max: number): string => {
        if (typeof v !== "string") return ""
        return v.length > max ? v.slice(0, max) : v
      }
      const clipAny = (v: any, max: number): string => {
        if (v === null || v === undefined) return ""
        const s = typeof v === "string" ? v : String(v)
        return s.length > max ? s.slice(0, max) : s
      }
      const mapFields = (fields: any): any[] => {
        if (!Array.isArray(fields)) return []
        return fields.slice(0, 20).map((f: any) => ({
          key: clipAny(f?.key, 128),
          title: clipAny(f?.title, 200),
          description: clipAny(f?.description, 1000),
          type: clipAny(f?.type, 32),
          required: f?.required === true,
          custom: f?.custom === true,
          multiple: f?.multiple === true,
          options: Array.isArray(f?.options)
            ? f.options.slice(0, 20).map((o: any) => ({
                label: clipAny(o?.label, 200),
                value: clipAny(o?.value, 200),
                description: clipAny(o?.description, 500),
              }))
            : [],
        }))
      }
      const mapAnswer = (answer: any): Record<string, string[]> => {
        const out: Record<string, string[]> = {}
        if (!answer || typeof answer !== "object" || Array.isArray(answer)) return out
        for (const key of Object.keys(answer).slice(0, 20)) {
          const v = (answer as any)[key]
          const list = Array.isArray(v) ? v : [v]
          out[key] = list.slice(0, 20).map((x: any) => clipAny(x, 500))
        }
        return out
      }
      const formPayload = (ev: any): any => {
        if (!ev || typeof ev !== "object") return undefined
        const data = ev.data ?? {}
        if (ev.type === "form.created") {
          const form = data.form
          if (!form || typeof form !== "object" || typeof form.id !== "string" || form.id.length === 0) return undefined
          return {
            type: "form",
            phase: "created",
            session_id: clipAny(form.sessionID, 128),
            form_id: clipAny(form.id, 128),
            title: clipAny(form.title, 200),
            kind: clipAny(form.metadata?.kind, 64),
            fields: mapFields(form.fields),
          }
        }
        if (ev.type === "form.replied") {
          if (typeof data.id !== "string" || data.id.length === 0) return undefined
          return {
            type: "form",
            phase: "replied",
            session_id: clipAny(data.sessionID, 128),
            form_id: clipAny(data.id, 128),
            answer: mapAnswer(data.answer),
          }
        }
        if (ev.type === "form.cancelled") {
          if (typeof data.id !== "string" || data.id.length === 0) return undefined
          return {
            type: "form",
            phase: "cancelled",
            session_id: clipAny(data.sessionID, 128),
            form_id: clipAny(data.id, 128),
            message: clipAny(data.message, 300),
          }
        }
        return undefined
      }
      const postEvent = async (payload: any) => {
        try {
          await fetch(eventsURL, {
            method: "POST",
            headers: { "Content-Type": "application/json", Authorization: "Bearer " + eventsToken },
            body: JSON.stringify(payload),
          })
        } catch {
          // 通知できなくても opencode 本体の動作は止めない。
        }
      }
      type FormWaitState = {
        formID: string
        sessionID: string
        done: boolean
        controller?: AbortController
      }
      const activeForms = new Map<string, FormWaitState>()
      const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))
      const finishForm = (state: FormWaitState) => {
        state.done = true
        state.controller?.abort()
        if (activeForms.get(state.formID) === state) activeForms.delete(state.formID)
      }
      const waitForAnswer = async (state: FormWaitState) => {
        let attempts = 0
        while (!state.done) {
          const controller = new AbortController()
          state.controller = controller
          let res: any
          try {
            const response = await fetch(eventsURL + "/wait", {
              method: "POST",
              headers: { "Content-Type": "application/json", Authorization: "Bearer " + eventsToken },
              body: JSON.stringify({ session_id: state.sessionID, form_id: state.formID }),
              signal: controller.signal,
            })
            if (!response.ok) {
              finishForm(state)
              return
            }
            res = await response.json()
            attempts = 0
          } catch {
            if (state.done) return
            attempts++
            await sleep(Math.min(5000, 1000 * attempts))
            continue
          }
          if (state.done) return
          const status = typeof res?.status === "string" ? res.status : ""
          if (status === "pending") continue
          if (status === "answered") {
            try {
              await ctx.session.form.reply({
                sessionID: state.sessionID,
                formID: state.formID,
                answer: res.answer ?? {},
              })
            } catch (e: any) {
              await postEvent({
                type: "form",
                phase: "failed",
                session_id: state.sessionID,
                form_id: state.formID,
                message: clipAny(e instanceof Error ? e.message : String(e ?? ""), 300),
              })
            }
            finishForm(state)
            return
          }
          if (status === "cancelled") {
            try {
              await ctx.session.form.cancel({
                sessionID: state.sessionID,
                formID: state.formID,
                message: clipAny(res.message, 300),
              })
            } catch {}
            finishForm(state)
            return
          }
          finishForm(state)
          return
        }
      }
      const handleFormEvent = async (ev: any) => {
        if (!ev || typeof ev !== "object") return
        if (ev.type === "form.created") {
          const payload = formPayload(ev)
          if (!payload) return
          await postEvent(payload)
          const data = ev.data ?? {}
          const form = data.form ?? {}
          if (typeof form.id !== "string" || form.id.length === 0) return
          const state: FormWaitState = {
            formID: form.id,
            sessionID: typeof form.sessionID === "string" ? form.sessionID : "",
            done: false,
          }
          const prev = activeForms.get(state.formID)
          if (prev) finishForm(prev)
          activeForms.set(state.formID, state)
          void waitForAnswer(state)
          return
        }
        if (ev.type === "form.replied" || ev.type === "form.cancelled") {
          const data = ev.data ?? {}
          if (typeof data.id === "string") {
            const state = activeForms.get(data.id)
            if (state) finishForm(state)
          }
          const payload = formPayload(ev)
          if (payload) await postEvent(payload)
        }
      }
      void (async () => {
        try {
          for await (const ev of events.subscribe({ types: ["form.created", "form.replied", "form.cancelled"] })) {
            await handleFormEvent(ev)
          }
        } catch {
          // 購読が切れても opencode 本体の動作は止めない。
        }
      })()
    }
  },
})
`
