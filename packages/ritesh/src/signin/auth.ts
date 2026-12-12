import * as oauth from "oauth4webapi"
import type { RemoteAuth } from "../contracts.js"

/** An issuer the server offers for sign-in, from /.well-known/rite-signin. */
export interface SigninIssuer {
  issuer: string
  client_id: string
  audience: string
  scopes: string[]
  /** The authorization parameter that picks an organization, when offered. */
  organization?: string
}

export interface SigninOptions {
  /** The ritesh server's origin; its /.well-known/rite-signin lists the issuers. */
  server: string
  /**
   * Where the refresh token is kept: "local" (default) keeps the sign-in across
   * tabs and restarts, "session" until the tab closes, "memory" until reload.
   */
  storage?: "local" | "session" | "memory"
  /** Where the provider sends the browser back. Default: this page, without its query. */
  redirectUri?: string
}

export interface Auth extends RemoteAuth {
  /** The issuers the server offers. */
  readonly issuers: readonly SigninIssuer[]
  /** The signed-in person's ID token claims; undefined when signed out. */
  readonly principal: Readonly<Record<string, unknown>> | undefined
  /** Why the last sign-in failed, when the page was loaded by a failed redirect. */
  readonly error: string | undefined
  /** Goes to the issuer's sign-in page; the page reloads at redirectUri. */
  login(options?: { issuer?: string, organization?: string }): Promise<void>
  /** Revokes the refresh token, forgets the tokens, and ends the provider's session. */
  logout(): Promise<void>
  /** Stops refreshing and listening, keeping the sign-in stored, for a page that drops this auth. */
  close(): void
}

/** What the browser gives sign-in; tests pass their own. */
export interface SigninEnv {
  fetch: typeof fetch
  location: { readonly href: string }
  replaceUrl: (url: string) => void
  navigate: (url: string) => void
  sessionStorage: Storage
  localStorage: Storage
  now: () => number
  setTimeout: (fn: () => void, ms: number) => unknown
  clearTimeout: (id: unknown) => void
  /** Runs fn holding a lock shared by this origin's tabs; absent without Web Locks. */
  lock?: <T>(name: string, fn: () => Promise<T>) => Promise<T>
  /** Hears another tab changing localStorage. Returns the unsubscribe. */
  onStorage: (fn: (key: string | null) => void) => () => void
}

/** Refresh this long before the access token expires. */
const EARLY_MS = 60_000
/** A failed scheduled refresh tries again this often while the token lasts. */
const RETRY_MS = 10_000
/** A login started more than this long ago is not finished. */
const TX_MS = 10 * 60_000
const CALLBACK_PARAMS = ["code", "state", "iss", "error", "error_description", "error_uri", "session_state"]

/** A sign-in: login is random per sign-in and kept across refreshes, so tabs tell a rotation from another person. */
interface Saved { issuer: string, login: string, refresh: string, claims?: Record<string, unknown> | undefined }
interface Tx { issuer: string, state: string, nonce: string, verifier: string, redirect: string, expires: number }

export function browserEnv(): SigninEnv {
  const locks = "locks" in navigator ? navigator.locks : undefined
  return {
    fetch: globalThis.fetch.bind(globalThis),
    location: globalThis.location,
    replaceUrl: (url) => { history.replaceState(history.state, "", url) },
    navigate: (url) => { location.assign(url) },
    sessionStorage: globalThis.sessionStorage,
    localStorage: globalThis.localStorage,
    now: Date.now,
    setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms),
    clearTimeout: (id) => { globalThis.clearTimeout(id as ReturnType<typeof setTimeout>) },
    ...(locks ? { lock: <T>(name: string, fn: () => Promise<T>) => locks.request(name, fn) } : {}),
    onStorage: (fn) => {
      const listener = (e: StorageEvent): void => { if (e.storageArea === localStorage) fn(e.key) }
      addEventListener("storage", listener)
      return () => { removeEventListener("storage", listener) }
    },
  }
}

/**
 * Reads the server's sign-in configuration and finishes a sign-in the page was
 * redirected back from. The result is the `auth` for remote().
 */
export async function signin(options: SigninOptions, env: SigninEnv = browserEnv()): Promise<Auth> {
  const server = new URL(options.server)
  const insecure = server.protocol === "http:" && loopback(server.hostname)
  if (server.protocol !== "https:" && !insecure) throw new Error("signin: the server must be https")
  // http only to loopback hosts, for development and tests: checked on each
  // request, since the library's switch would allow it to any host.
  const http = {
    [oauth.customFetch]: (url: string, o: oauth.CustomFetchOptions<string, unknown>) =>
      secure(url) ? env.fetch(url, o as RequestInit) : Promise.reject(new Error(`signin: refusing http to ${new URL(url).host}`)),
    // eslint-disable-next-line @typescript-eslint/no-deprecated
    [oauth.allowInsecureRequests]: insecure,
  }
  const res = await env.fetch(new URL("/.well-known/rite-signin", server))
  if (!res.ok) throw new Error(`signin: ${server.origin} answered ${res.status} for its sign-in configuration`)
  const issuers = ((await res.json()) as { issuers?: SigninIssuer[] }).issuers ?? []

  const key = `rite.signin:${server.origin}`
  const txKey = `rite.signin.tx:${server.origin}`
  // Without a lock shared by tabs, they could spend one rotating refresh
  // token twice, so "local" falls back to the tab's own storage.
  const lock = env.lock ?? (<T>(_: string, fn: () => Promise<T>) => fn())
  const mode = options.storage === "local" || options.storage === undefined ? (env.lock ? "local" : "session") : options.storage
  const store: Storage | undefined = mode === "local" ? env.localStorage : mode === "session" ? env.sessionStorage : undefined
  const redirect = options.redirectUri ?? pageUrl(env.location.href)

  const servers = new Map<string, Promise<oauth.AuthorizationServer>>()
  const metadata = (issuer: string): Promise<oauth.AuthorizationServer> => {
    let p = servers.get(issuer)
    if (!p) {
      const url = new URL(issuer)
      p = oauth.discoveryRequest(url, http).then((r) => oauth.processDiscoveryResponse(url, r))
      p.catch(() => servers.delete(issuer))
      servers.set(issuer, p)
    }
    return p
  }
  const offered = (issuer: string): SigninIssuer => {
    const is = issuers.find((i) => i.issuer === issuer)
    if (!is) throw new Error(`signin: ${issuer} is not offered by ${server.origin}`)
    return is
  }

  let saved: Saved | undefined = load(store, key)
  let access: { token: string, expires: number } | undefined
  let refreshAt = 0
  let refreshing: Promise<string> | undefined
  let timer: unknown
  // Bumped on sign-out and on another tab's sign-in, so a refresh begun
  // before then cannot restore what was dropped.
  let generation = 0
  let error: string | undefined
  const listeners = new Set<(s: { token: string, expires: number } | undefined) => void>()
  let closed = false
  let unlisten = (): void => {}
  const emit = (): void => { if (!closed) for (const fn of listeners) fn(access) }

  // A session without a refresh token cannot outlive the page, so it is not
  // stored; storing it would also leave other tabs on the session it replaced.
  const save = (s: Saved | undefined): void => {
    saved = s
    if (!store) return
    if (s?.refresh) store.setItem(key, JSON.stringify(s))
    else store.removeItem(key)
  }
  // Drops the access token, telling remotes; forget also drops the session.
  const drop = (signedIn: boolean): void => {
    generation++
    env.clearTimeout(timer)
    const was = signedIn || access !== undefined
    access = undefined
    if (was) emit()
  }
  const forget = (): void => {
    const was = saved !== undefined
    save(undefined)
    drop(was)
  }
  // A refresh response carries the session's refresh token and claims
  // forward when it omits them; a new sign-in starts from nothing.
  const accept = (is: SigninIssuer, r: oauth.TokenEndpointResponse, prev?: Saved): string => {
    const claims = oauth.getValidatedIdTokenClaims(r) as Record<string, unknown> | undefined
    save({ issuer: is.issuer, login: prev?.login ?? oauth.generateRandomState(), refresh: r.refresh_token ?? prev?.refresh ?? "", claims: claims ?? prev?.claims })
    const life = (r.expires_in ?? 300) * 1000
    access = { token: r.access_token, expires: env.now() + life }
    refreshAt = access.expires - Math.min(EARLY_MS, life / 2)
    if (saved?.refresh) schedule(refreshAt)
    emit()
    return access.token
  }
  // A failed refresh tries again while the access token still works, so a
  // brief outage does not end the connections using it.
  const schedule = (at: number): void => {
    env.clearTimeout(timer)
    if (closed) return
    timer = env.setTimeout(() => {
      void refresh().catch(() => {
        if (saved?.refresh && access && env.now() + RETRY_MS < access.expires) schedule(env.now() + RETRY_MS)
      })
    }, Math.max(at - env.now(), 0))
  }

  // One refresh at a time, and across tabs: with rotation, two tabs spending
  // the same refresh token would look like theft to the provider.
  const refresh = (): Promise<string> => {
    refreshing ??= lock(key, async () => {
      if (store === env.localStorage) adopt(load(store, key))
      const s = saved
      const g = generation
      if (!s?.refresh) throw new Error("not signed in")
      const is = offered(s.issuer)
      const as = await metadata(is.issuer)
      const client = { client_id: is.client_id }
      let r: oauth.TokenEndpointResponse
      try {
        r = await oauth.processRefreshTokenResponse(as, client, await oauth.refreshTokenGrantRequest(as, client, oauth.None(), s.refresh, http))
      } catch (e) {
        // The provider refused the refresh token: signed out. Anything else
        // (offline, a 5xx, rate limited) keeps it for the next try.
        if (g === generation && e instanceof oauth.ResponseBodyError && e.error === "invalid_grant") forget()
        throw e
      }
      if (g !== generation) {
        if (r.refresh_token) void revoke(is, as, r.refresh_token)
        throw new Error("signed out")
      }
      return accept(is, r, s)
    }).finally(() => { refreshing = undefined })
    return refreshing
  }

  // Takes what another tab stored. Signed out there: this tab follows and
  // leaves the storage alone. Another sign-in there: a connection cannot
  // change whose it is, so remotes drop the old token first. Returns whether
  // the sign-in changed.
  function adopt(next: Saved | undefined): boolean {
    if (!next) {
      const was = saved !== undefined
      saved = undefined
      drop(was)
      return false
    }
    const changed = next.login !== saved?.login
    saved = next
    if (changed) drop(false)
    return changed
  }

  const revoke = async (is: SigninIssuer, as: oauth.AuthorizationServer, token: string): Promise<void> => {
    if (!as.revocation_endpoint) return
    try {
      const client = { client_id: is.client_id }
      await oauth.processRevocationResponse(await oauth.revocationRequest(as, client, oauth.None(), token, { ...http, additionalParameters: { token_type_hint: "refresh_token" } }))
    } catch { /* signed out here either way */ }
  }

  // Back from the provider: only to a sign-in this tab started.
  const here = new URL(env.location.href)
  const tx = loadTx(env.sessionStorage, txKey)
  if (tx && here.searchParams.get("state") === tx.state && (here.searchParams.has("code") || here.searchParams.has("error"))) {
    env.sessionStorage.removeItem(txKey)
    const clean = new URL(here)
    for (const p of CALLBACK_PARAMS) clean.searchParams.delete(p)
    env.replaceUrl(clean.href)
    try {
      if (tx.expires < env.now()) throw new Error("the sign-in took too long; sign in again")
      const is = offered(tx.issuer)
      const as = await metadata(is.issuer)
      const client = { client_id: is.client_id }
      const params = oauth.validateAuthResponse(as, client, here, tx.state)
      // Under the refresh lock, so another tab's refresh of the session this
      // replaces cannot write after it.
      await lock(key, async () => {
        const r = await oauth.authorizationCodeGrantRequest(as, client, oauth.None(), params, tx.redirect, tx.verifier, http)
        accept(is, await oauth.processAuthorizationCodeResponse(as, client, r, { expectedNonce: tx.nonce }))
      })
    } catch (e) {
      error = e instanceof oauth.AuthorizationResponseError ? e.error_description ?? e.error : (e as Error).message
    }
  }

  if (store === env.localStorage) {
    unlisten = env.onStorage((k) => {
      if (k !== key && k !== null) return
      if (adopt(load(store, key))) void refresh().catch(() => {})
    })
  }

  return {
    issuers,
    get principal() { return saved?.claims },
    get error() { return error },
    token: async () => {
      if (access && (env.now() < refreshAt || (!saved?.refresh && env.now() < access.expires))) return access.token
      try {
        return await refresh()
      } catch (e) {
        // Refreshing early failed (offline, rate limited): the token still works.
        if (saved && access && env.now() < access.expires) return access.token
        throw e
      }
    },
    subscribe: (fn) => {
      listeners.add(fn)
      return () => { listeners.delete(fn) }
    },
    login: async ({ issuer, organization } = {}) => {
      const is = issuer ? offered(issuer) : only(issuers, server.origin)
      if (organization && !is.organization) throw new Error(`signin: ${is.issuer} offers no organizations`)
      const as = await metadata(is.issuer)
      if (!as.authorization_endpoint || !secure(as.authorization_endpoint)) throw new Error(`signin: ${is.issuer} has no https authorization endpoint`)
      const verifier = oauth.generateRandomCodeVerifier()
      const tx: Tx = {
        issuer: is.issuer,
        state: oauth.generateRandomState(),
        nonce: oauth.generateRandomNonce(),
        verifier,
        redirect,
        expires: env.now() + TX_MS,
      }
      const url = new URL(as.authorization_endpoint)
      const q = url.searchParams
      q.set("client_id", is.client_id)
      q.set("redirect_uri", redirect)
      q.set("response_type", "code")
      q.set("scope", is.scopes.join(" "))
      q.set("code_challenge", await oauth.calculatePKCECodeChallenge(verifier))
      q.set("code_challenge_method", "S256")
      q.set("state", tx.state)
      q.set("nonce", tx.nonce)
      // RFC 8707's resource, and audience for providers that predate it (Auth0).
      q.set("resource", is.audience)
      q.set("audience", is.audience)
      if (organization && is.organization) q.set(is.organization, organization)
      env.sessionStorage.setItem(txKey, JSON.stringify(tx))
      env.navigate(url.href)
    },
    close: () => {
      closed = true
      env.clearTimeout(timer)
      unlisten()
      listeners.clear()
    },
    logout: async () => {
      const own = saved
      saved = undefined
      drop(own !== undefined)
      // Then, after any tab's refresh in flight, the newest stored token of
      // this sign-in. Another sign-in stored since is another tab's to keep.
      const s = await lock(key, () => {
        const latest = store === env.localStorage ? load(store, key) : undefined
        if (latest && own && latest.login !== own.login) return Promise.resolve(own)
        store?.removeItem(key)
        return Promise.resolve(latest ?? own)
      })
      if (!s) return
      const is = issuers.find((i) => i.issuer === s.issuer)
      if (!is) return
      const as = await metadata(is.issuer).catch(() => undefined)
      if (!as) return
      if (s.refresh) await revoke(is, as, s.refresh)
      if (as.end_session_endpoint && secure(as.end_session_endpoint)) {
        const url = new URL(as.end_session_endpoint)
        url.searchParams.set("client_id", is.client_id)
        url.searchParams.set("post_logout_redirect_uri", redirect)
        env.navigate(url.href)
      }
    },
  }
}

function only(issuers: readonly SigninIssuer[], server: string): SigninIssuer {
  const [first, ...rest] = issuers
  if (first && rest.length === 0) return first
  if (!first) throw new Error(`signin: ${server} offers no sign-in`)
  throw new Error(`signin: pick an issuer: ${issuers.map((i) => i.issuer).join(", ")}`)
}

function pageUrl(href: string): string {
  const u = new URL(href)
  return u.origin + u.pathname
}

/** https, or http to a loopback host for development. */
function secure(url: string): boolean {
  const u = new URL(url)
  return u.protocol === "https:" || (u.protocol === "http:" && loopback(u.hostname))
}

function loopback(host: string): boolean {
  return host === "localhost" || host === "127.0.0.1" || host === "[::1]"
}

function load(store: Storage | undefined, key: string): Saved | undefined {
  try {
    const v = JSON.parse(store?.getItem(key) ?? "null") as Saved | null
    return v && typeof v.issuer === "string" && typeof v.login === "string" && typeof v.refresh === "string" && v.refresh ? v : undefined
  } catch {
    return undefined
  }
}

function loadTx(store: Storage, key: string): Tx | undefined {
  try {
    return (JSON.parse(store.getItem(key) ?? "null") as Tx | null) ?? undefined
  } catch {
    return undefined
  }
}
