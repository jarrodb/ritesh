import { describe, expect, it } from "vitest"
import { type Auth, commands, signin, type SigninEnv, type SigninOptions } from "../src/signin.js"
import type { CommandDef } from "../src/contracts.js"
import { run } from "./commands/support.js"

const SERVER = "https://hub.example"
const ISSUER = "https://id.example/"
const PAGE = "https://app.example/term"

class MemStorage implements Storage {
  private m = new Map<string, string>()
  get length(): number { return this.m.size }
  clear(): void { this.m.clear() }
  getItem(k: string): string | null { return this.m.get(k) ?? null }
  key(i: number): string | null { return [...this.m.keys()][i] ?? null }
  removeItem(k: string): void { this.m.delete(k) }
  setItem(k: string, v: string): void { this.m.set(k, v) }
}

function b64url(b: string | Uint8Array): string {
  const bytes = typeof b === "string" ? new TextEncoder().encode(b) : b
  return Buffer.from(bytes).toString("base64url")
}

async function s256(v: string): Promise<string> {
  return b64url(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(v))))
}

/** An OIDC provider with PKCE, single-use codes, and refresh token rotation with reuse detection. */
class Provider {
  now = 1_800_000_000_000
  codes = new Map<string, { challenge: string, redirect: string, nonce: string, used: boolean }>()
  refresh = new Map<string, "live" | "spent">()
  revoked: string[] = []
  tokenRequests = 0
  down = false
  issParam = true
  /** Seconds an access token lasts. */
  life = 600
  /** The code exchange returns no refresh token. */
  noRefresh = false
  /** The token endpoint answers this OAuth error, with this status. */
  oauthError: [number, string] | undefined
  /** The token endpoint waits for this before answering. */
  gate: Promise<void> | undefined
  sub = "auth0|alice"
  private n = 0

  discovery(): Record<string, unknown> {
    return {
      issuer: ISSUER,
      authorization_endpoint: `${ISSUER}authorize`,
      token_endpoint: `${ISSUER}oauth/token`,
      revocation_endpoint: `${ISSUER}oauth/revoke`,
      end_session_endpoint: `${ISSUER}oidc/logout`,
      jwks_uri: `${ISSUER}.well-known/jwks.json`,
      authorization_response_iss_parameter_supported: this.issParam,
      id_token_signing_alg_values_supported: ["RS256"],
    }
  }

  /** What the provider redirects back with after the person signs in. */
  approve(authorizeUrl: string, over: Record<string, string> = {}): string {
    const q = new URL(authorizeUrl).searchParams
    const code = `code${++this.n}`
    this.codes.set(code, { challenge: q.get("code_challenge") ?? "", redirect: q.get("redirect_uri") ?? "", nonce: q.get("nonce") ?? "", used: false })
    const back = new URL(q.get("redirect_uri") ?? "")
    back.searchParams.set("code", code)
    back.searchParams.set("state", q.get("state") ?? "")
    back.searchParams.set("iss", ISSUER)
    for (const [k, v] of Object.entries(over)) back.searchParams.set(k, v)
    return back.href
  }

  idToken(nonce?: string): string {
    const s = Math.floor(this.now / 1000)
    const claims = { iss: ISSUER, sub: this.sub, aud: "spa", iat: s, exp: s + 3600, name: "Alice", email: "alice@example.com", org_id: "org_1", ...(nonce ? { nonce } : {}) }
    return `${b64url(JSON.stringify({ alg: "RS256", typ: "JWT" }))}.${b64url(JSON.stringify(claims))}.${b64url("sig")}`
  }

  tokens(nonce?: string, refresh = true): Record<string, unknown> {
    const rt = `rt${++this.n}`
    if (refresh) this.refresh.set(rt, "live")
    return {
      access_token: `at${this.n}`, token_type: "Bearer", expires_in: this.life, id_token: this.idToken(nonce), scope: "openid profile offline_access",
      ...(refresh ? { refresh_token: rt } : {}),
    }
  }

  async token(form: URLSearchParams): Promise<Response> {
    this.tokenRequests++
    await this.gate
    if (this.down) return new Response("busy", { status: 503 })
    if (this.oauthError) return new Response(JSON.stringify({ error: this.oauthError[1] }), { status: this.oauthError[0], headers: { "content-type": "application/json" } })
    if (form.get("grant_type") === "authorization_code") {
      const c = this.codes.get(form.get("code") ?? "")
      if (!c || c.used || c.redirect !== form.get("redirect_uri") || c.challenge !== await s256(form.get("code_verifier") ?? "")) return invalidGrant()
      c.used = true
      return json(this.tokens(c.nonce, !this.noRefresh))
    }
    const rt = form.get("refresh_token") ?? ""
    if (this.refresh.get(rt) !== "live") {
      // Reuse of a spent token revokes the whole family.
      for (const k of this.refresh.keys()) this.refresh.set(k, "spent")
      return invalidGrant()
    }
    this.refresh.set(rt, "spent")
    return json(this.tokens())
  }

  fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const url = new URL(input instanceof Request ? input.url : input.toString())
    const body = new URLSearchParams(init?.body as string | undefined)
    if (url.pathname === "/.well-known/rite-signin") {
      return json({ issuers: [{ issuer: ISSUER, client_id: "spa", audience: "https://hub.example", scopes: ["openid", "profile", "offline_access"], organization: "organization" }] })
    }
    if (url.href === `${ISSUER}.well-known/openid-configuration`) return json(this.discovery())
    if (url.href === `${ISSUER}oauth/token`) return this.token(body)
    if (url.href === `${ISSUER}oauth/revoke`) {
      this.revoked.push(body.get("token") ?? "")
      return new Response(null, { status: 200 })
    }
    return new Response("not found", { status: 404 })
  }
}

function json(v: unknown): Response {
  return new Response(JSON.stringify(v), { status: 200, headers: { "content-type": "application/json" } })
}

function invalidGrant(): Response {
  return new Response(JSON.stringify({ error: "invalid_grant", error_description: "refused" }), { status: 400, headers: { "content-type": "application/json" } })
}

/** A browser: one page, its storage, its timers, and where it was sent. */
class Browser {
  href = PAGE
  navigated: string[] = []
  local = new MemStorage()
  session = new MemStorage()
  timers: Array<{ at: number, fn: () => void }> = []
  private held: Promise<unknown> = Promise.resolve()
  storageListeners: Array<(key: string | null) => void> = []
  constructor(readonly idp: Provider) {}

  locks = true

  env(): SigninEnv {
    const href = (): string => this.href
    const env: SigninEnv = {
      fetch: this.idp.fetch,
      location: { get href() { return href() } },
      replaceUrl: (url) => { this.href = url },
      navigate: (url) => { this.navigated.push(url) },
      sessionStorage: this.session,
      localStorage: this.local,
      now: () => this.idp.now,
      setTimeout: (fn, ms) => { const t = { at: this.idp.now + ms, fn }; this.timers.push(t); return t },
      clearTimeout: (t) => { this.timers = this.timers.filter((x) => x !== t) },
      lock: <T>(_: string, fn: () => Promise<T>): Promise<T> => {
        const run = this.held.then(fn)
        this.held = run.catch(() => {})
        return run
      },
      onStorage: (fn) => { this.storageListeners.push(fn); return () => {} },
    }
    if (!this.locks) delete env.lock
    return env
  }

  open(o: Partial<SigninOptions> = {}): Promise<Auth> {
    return signin({ server: SERVER, ...o }, this.env())
  }

  /** Signs in through the provider and comes back. */
  async signIn(o: Partial<SigninOptions> = {}, organization?: string): Promise<Auth> {
    const a = await this.open(o)
    await a.login(organization ? { organization } : {})
    this.href = this.idp.approve(this.navigated.at(-1) ?? "")
    return this.open(o)
  }
}

function world(): { idp: Provider, b: Browser } {
  const idp = new Provider()
  return { idp, b: new Browser(idp) }
}

describe("signin", () => {
  it("signs in with PKCE, state, nonce, and the audience", async () => {
    const { b } = world()
    const a = await b.open()
    expect(a.principal).toBeUndefined()
    await a.login({ organization: "acme" })
    const q = new URL(b.navigated[0] ?? "").searchParams
    expect(Object.fromEntries(q)).toMatchObject({
      client_id: "spa", redirect_uri: PAGE, response_type: "code", scope: "openid profile offline_access",
      code_challenge_method: "S256", resource: "https://hub.example", audience: "https://hub.example", organization: "acme",
    })
    expect(q.get("state")).toBeTruthy()
    expect(q.get("nonce")).toBeTruthy()

    b.href = b.idp.approve(b.navigated[0] ?? "")
    const back = await b.open()
    expect(back.error).toBeUndefined()
    expect(back.principal).toMatchObject({ sub: "auth0|alice", email: "alice@example.com", org_id: "org_1" })
    expect(b.href).toBe(PAGE)
    expect(await back.token()).toMatch(/^at/)
  })

  it("ignores a response whose state does not match, and keeps the login pending", async () => {
    const { b, idp } = world()
    const a = await b.open()
    await a.login()
    const forged = idp.approve(b.navigated[0] ?? "", { state: "forged" })
    b.href = forged
    const back = await b.open()
    expect(back.principal).toBeUndefined()
    expect(b.href).toBe(forged)
    expect(idp.tokenRequests).toBe(0)
    // The real callback still finishes it.
    b.href = idp.approve(b.navigated[0] ?? "")
    expect((await b.open()).principal).toBeDefined()
  })

  it("refuses a response from another issuer", async () => {
    const { b } = world()
    const a = await b.open()
    await a.login()
    b.href = b.idp.approve(b.navigated[0] ?? "", { iss: "https://evil.example/" })
    const back = await b.open()
    expect(back.principal).toBeUndefined()
    expect(back.error).toMatch(/iss/)
  })

  it("does not spend a code twice", async () => {
    const { b, idp } = world()
    const a = await b.open()
    await a.login()
    const callback = idp.approve(b.navigated[0] ?? "")
    b.href = callback
    expect((await b.open()).principal).toBeDefined()
    b.local.clear()
    b.href = callback
    const again = await b.open()
    expect(again.principal).toBeUndefined()
    expect(idp.tokenRequests).toBe(1)
  })

  it("leaves a page's own state and code alone when no sign-in was started", async () => {
    const { b, idp } = world()
    b.href = `${PAGE}?state=tab2&code=7`
    const a = await b.open()
    expect(a.error).toBeUndefined()
    expect(b.href).toBe(`${PAGE}?state=tab2&code=7`)
    expect(idp.tokenRequests).toBe(0)
  })

  it("refuses a sign-in that took too long", async () => {
    const { b, idp } = world()
    const a = await b.open()
    await a.login()
    idp.now += 11 * 60_000
    b.href = idp.approve(b.navigated[0] ?? "")
    expect((await b.open()).error).toMatch(/too long/)
  })

  it("reports the provider's error", async () => {
    const { b } = world()
    const a = await b.open()
    await a.login()
    const q = new URL(b.navigated[0] ?? "").searchParams
    b.href = `${PAGE}?error=access_denied&error_description=user+said+no&state=${q.get("state") ?? ""}&iss=${encodeURIComponent(ISSUER)}`
    expect((await b.open()).error).toBe("user said no")
  })

  it("refreshes before expiry, rotates the refresh token, and keeps it across reloads", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const first = await a.token()
    const seen: Array<string | undefined> = []
    a.subscribe((s) => seen.push(s?.token))
    idp.now += 9.5 * 60_000
    const second = await a.token()
    expect(second).not.toBe(first)
    expect(seen).toEqual([second])
    const stored = JSON.parse(b.local.getItem(`rite.signin:${SERVER}`) ?? "{}") as { refresh: string }
    expect(idp.refresh.get(stored.refresh)).toBe("live")

    b.href = PAGE
    const reloaded = await b.open()
    expect(reloaded.principal).toMatchObject({ sub: "auth0|alice" })
    expect(await reloaded.token()).toMatch(/^at/)
  })

  it("schedules the refresh, so a remote hears the new token", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const seen: string[] = []
    a.subscribe((s) => { if (s) seen.push(s.token) })
    expect(b.timers).toHaveLength(1)
    const t = b.timers[0]
    idp.now = t?.at ?? 0
    t?.fn()
    await expect.poll(() => seen.length).toBe(1)
  })

  it("shares one refresh between callers", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    idp.now += 20 * 60_000
    const before = idp.tokenRequests
    const [x, y] = await Promise.all([a.token(), a.token()])
    expect(x).toBe(y)
    expect(idp.tokenRequests - before).toBe(1)
  })

  it("signs out when the provider refuses the refresh token", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const seen: unknown[] = []
    a.subscribe((s) => seen.push(s))
    for (const k of idp.refresh.keys()) idp.refresh.set(k, "spent")
    idp.now += 20 * 60_000
    await expect(a.token()).rejects.toThrow()
    expect(a.principal).toBeUndefined()
    expect(seen).toEqual([undefined])
    expect(b.local.getItem(`rite.signin:${SERVER}`)).toBeNull()
  })

  it("keeps the sign-in when the provider rate limits", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    idp.now += 20 * 60_000
    idp.oauthError = [429, "temporarily_unavailable"]
    await expect(a.token()).rejects.toThrow()
    expect(a.principal).toBeDefined()
    expect(b.local.getItem(`rite.signin:${SERVER}`)).not.toBeNull()
  })

  it("does not let a refresh that was in flight undo a sign-out", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    idp.now += 20 * 60_000
    let open = (): void => {}
    idp.gate = new Promise((resolve) => { open = resolve })
    const seen: unknown[] = []
    a.subscribe((s) => seen.push(s))
    const pending = a.token()
    await expect.poll(() => idp.tokenRequests).toBe(2)
    const out = a.logout()
    expect(a.principal).toBeUndefined()
    open()
    await out
    await expect(pending).rejects.toThrow(/signed out/)
    expect(a.principal).toBeUndefined()
    expect(b.local.getItem(`rite.signin:${SERVER}`)).toBeNull()
    expect(seen).toEqual([undefined])
  })

  it("does not keep the last person's refresh token on a new sign-in", async () => {
    const { b, idp } = world()
    await b.signIn()
    idp.noRefresh = true
    idp.sub = "auth0|bob"
    b.href = PAGE
    const a = await b.signIn()
    expect(a.principal).toMatchObject({ sub: "auth0|bob" })
    expect(b.local.getItem(`rite.signin:${SERVER}`) ?? "").not.toMatch(/"refresh":"rt/)
  })

  it("refreshes short tokens halfway, not in a loop", async () => {
    const { b, idp } = world()
    idp.life = 30
    await b.signIn()
    expect(b.timers.map((t) => t.at - idp.now)).toEqual([15_000])
  })

  it("follows another tab: a rotated token, a different person, a sign-out", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const key = `rite.signin:${SERVER}`
    const seen: Array<string | undefined> = []
    a.subscribe((s) => seen.push(s?.token))
    const tell = (): void => { for (const fn of b.storageListeners) fn(key) }
    const other = JSON.parse(b.local.getItem(key) ?? "{}") as { refresh: string, claims: Record<string, unknown> }

    // Same person, token rotated there: nothing to tell remotes.
    const rotated = idp.tokens() as { refresh_token: string }
    b.local.setItem(key, JSON.stringify({ ...other, refresh: rotated.refresh_token }))
    tell()
    expect(seen).toEqual([])

    // Another person: remotes drop the old token, then get the new one.
    idp.sub = "auth0|bob"
    const bob = idp.tokens() as { refresh_token: string }
    b.local.setItem(key, JSON.stringify({ ...other, login: "bob's", refresh: bob.refresh_token, claims: { ...other.claims, sub: "auth0|bob" } }))
    tell()
    await expect.poll(() => seen.length).toBe(2)
    expect(seen[0]).toBeUndefined()
    expect(a.principal).toMatchObject({ sub: "auth0|bob" })

    b.local.removeItem(key)
    tell()
    expect(seen.at(-1)).toBeUndefined()
    expect(a.principal).toBeUndefined()
  })

  it("tells another tab's rotation from another sign-in by its login, not its claims", async () => {
    const { b } = world()
    const a = await b.signIn()
    const key = `rite.signin:${SERVER}`
    const seen: Array<string | undefined> = []
    a.subscribe((s) => seen.push(s?.token))
    const cur = JSON.parse(b.local.getItem(key) ?? "{}") as { claims: Record<string, unknown> }
    // A refresh there, whatever its claims: the same sign-in.
    b.local.setItem(key, JSON.stringify({ ...cur, claims: { ...cur.claims, iat: 1, nonce_of_the_day: "x" } }))
    for (const fn of b.storageListeners) fn(key)
    expect(seen).toEqual([])
    // A sign-in there into another organization: another principal.
    b.local.setItem(key, JSON.stringify({ ...cur, login: "new", claims: { ...cur.claims, org_id: "org_2" } }))
    for (const fn of b.storageListeners) fn(key)
    expect(seen[0]).toBeUndefined()
  })

  it("uses an access token until it expires when there is no refresh token", async () => {
    const { b, idp } = world()
    idp.noRefresh = true
    const a = await b.signIn()
    const t = await a.token()
    idp.now += 9.5 * 60_000
    expect(await a.token()).toBe(t)
    expect(b.timers).toEqual([])
  })

  it("retries a scheduled refresh that failed while the token lasts", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const seen: string[] = []
    a.subscribe((s) => { if (s) seen.push(s.token) })
    idp.down = true
    const first = b.timers[0]
    idp.now = first?.at ?? 0
    first?.fn()
    await expect.poll(() => b.timers.length === 1 && b.timers[0] !== first).toBe(true)
    idp.down = false
    const retry = b.timers[0]
    idp.now = retry?.at ?? 0
    retry?.fn()
    await expect.poll(() => seen.length).toBe(1)
  })

  it("revokes the newest refresh token when another tab rotated it", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const key = `rite.signin:${SERVER}`
    const cur = JSON.parse(b.local.getItem(key) ?? "{}") as Record<string, unknown>
    b.local.setItem(key, JSON.stringify({ ...cur, refresh: "rt-newest" }))
    await a.logout()
    expect(idp.revoked).toEqual(["rt-newest"])
  })

  it("signs out after another tab's refresh in flight, and revokes what it got", async () => {
    const { b, idp } = world()
    const tabA = await b.signIn()
    b.href = PAGE
    const tabB = await b.open()
    idp.now += 20 * 60_000
    let open = (): void => {}
    idp.gate = new Promise((resolve) => { open = resolve })
    const refreshing = tabA.token()
    await expect.poll(() => idp.tokenRequests).toBe(2)
    const out = tabB.logout()
    open()
    const rotated = await refreshing
    await out
    expect(rotated).toMatch(/^at/)
    expect(b.local.getItem(`rite.signin:${SERVER}`)).toBeNull()
    // The token tab A's refresh stored is the one revoked.
    expect(idp.revoked).toHaveLength(1)
    expect(idp.refresh.get(idp.revoked[0] ?? "")).toBe("live")
  })

  it("keeps handing out the token while it lasts when an early refresh fails", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const t = await a.token()
    idp.now += 9.5 * 60_000
    idp.down = true
    expect(await a.token()).toBe(t)
  })

  it("refuses a provider whose sign-in page is not https", async () => {
    const { b, idp } = world()
    const disco = idp.discovery.bind(idp)
    idp.discovery = () => ({ ...disco(), authorization_endpoint: "http://id.example/authorize" })
    const a = await b.open()
    await expect(a.login()).rejects.toThrow(/https/)
    expect(b.navigated).toEqual([])
  })

  it("notices another sign-in when a refresh rereads storage first", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const key = `rite.signin:${SERVER}`
    const seen: Array<string | undefined> = []
    a.subscribe((s) => seen.push(s?.token))
    const cur = JSON.parse(b.local.getItem(key) ?? "{}") as Record<string, unknown>
    idp.sub = "auth0|bob"
    const bob = idp.tokens() as { refresh_token: string }
    b.local.setItem(key, JSON.stringify({ ...cur, login: "bob's", refresh: bob.refresh_token }))
    idp.now += 20 * 60_000
    await a.token()
    expect(seen).toHaveLength(2)
    expect(seen[0]).toBeUndefined()
  })

  it("close stops refreshing and keeps the sign-in stored", async () => {
    const { b } = world()
    const a = await b.signIn()
    a.close()
    expect(b.timers).toEqual([])
    expect(b.local.getItem(`rite.signin:${SERVER}`)).not.toBeNull()
  })

  it("leaves another tab's newer sign-in alone on logout", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const key = `rite.signin:${SERVER}`
    const mine = (JSON.parse(b.local.getItem(key) ?? "{}") as { refresh: string }).refresh
    const theirs = JSON.stringify({ issuer: ISSUER, login: "theirs", refresh: "rt-theirs" })
    b.local.setItem(key, theirs)
    await a.logout()
    expect(b.local.getItem(key)).toBe(theirs)
    expect(idp.revoked).toEqual([mine])
  })

  it("keeps the refresh token in the tab without Web Locks", async () => {
    const { b } = world()
    b.locks = false
    await b.signIn()
    expect(b.local.getItem(`rite.signin:${SERVER}`)).toBeNull()
    expect(b.session.getItem(`rite.signin:${SERVER}`)).not.toBeNull()
  })

  it("sends tokens over http only to loopback hosts", async () => {
    const { b, idp } = world()
    const disco = idp.discovery.bind(idp)
    idp.discovery = () => ({ ...disco(), token_endpoint: "http://id.example/oauth/token" })
    const a = await b.signIn({ server: "http://127.0.0.1:8080" })
    expect(a.principal).toBeUndefined()
    expect(a.error).toMatch(/refusing http to id.example/)
    expect(idp.tokenRequests).toBe(0)
  })

  it("keeps the sign-in when the provider is down", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    idp.now += 20 * 60_000
    idp.down = true
    await expect(a.token()).rejects.toThrow()
    expect(a.principal).toBeDefined()
    idp.down = false
    expect(await a.token()).toMatch(/^at/)
  })

  it.each([
    ["local", "local"],
    ["session", "session"],
    ["memory", undefined],
  ] as const)("storage %s keeps the refresh token in %s", async (storage, where) => {
    const { b } = world()
    await b.signIn({ storage })
    const key = `rite.signin:${SERVER}`
    expect(b.local.getItem(key) !== null).toBe(where === "local")
    expect(b.session.getItem(key) !== null).toBe(where === "session")
  })

  it("signs out: revokes, forgets, and ends the provider's session", async () => {
    const { b, idp } = world()
    const a = await b.signIn()
    const rt = (JSON.parse(b.local.getItem(`rite.signin:${SERVER}`) ?? "{}") as { refresh: string }).refresh
    const seen: unknown[] = []
    a.subscribe((s) => seen.push(s))
    await a.logout()
    expect(idp.revoked).toEqual([rt])
    expect(a.principal).toBeUndefined()
    expect(seen).toEqual([undefined])
    expect(b.local.getItem(`rite.signin:${SERVER}`)).toBeNull()
    const end = new URL(b.navigated.at(-1) ?? "")
    expect(end.origin + end.pathname).toBe(`${ISSUER}oidc/logout`)
    expect(end.searchParams.get("post_logout_redirect_uri")).toBe(PAGE)
  })

  it("refuses an http server that is not loopback", async () => {
    const { b } = world()
    await expect(b.open({ server: "http://hub.example" })).rejects.toThrow(/https/)
  })
})

describe("signin commands", () => {
  const byName = (a: Auth, name: string): CommandDef => {
    const def = commands(a).find((c) => c.name === name)
    if (!def) throw new Error(`no ${name}`)
    return def
  }

  it("whoami prints the signed-in person", async () => {
    const { b } = world()
    const a = await b.signIn()
    const r = await run(byName(a, "whoami"))
    expect(r.code).toBe(0)
    expect(r.stdout).toBe("name: Alice\nemail: alice@example.com\norganization: org_1\nsubject: auth0|alice\nissuer: https://id.example/\n")
  })

  it("whoami and logout say when no one is signed in", async () => {
    const { b } = world()
    const a = await b.open()
    expect(await run(byName(a, "whoami"))).toMatchObject({ code: 1, stdout: "not signed in\n" })
    expect(await run(byName(a, "logout"))).toMatchObject({ code: 1, stderr: "logout: not signed in\n" })
  })

  it("login goes to the provider, into the organization named", async () => {
    const { b } = world()
    const a = await b.open()
    await run(byName(a, "login"), ["acme"])
    expect(new URL(b.navigated[0] ?? "").searchParams.get("organization")).toBe("acme")
  })
})
