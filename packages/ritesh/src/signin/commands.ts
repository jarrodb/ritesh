import type { CommandDef } from "../contracts.js"
import { defineCommand } from "../define.js"
import type { Auth } from "./auth.js"

/** login, logout, and whoami for a shell: createRite({ commands: commands(auth) }). */
export function commands(auth: Auth): CommandDef[] {
  return [
    defineCommand({
      name: "login",
      summary: "sign in",
      usage: "login [--issuer url] [organization]",
      flags: { issuer: { long: "issuer", type: "string", description: "the issuer to sign in at, when the server offers several" } },
      manual: "Goes to the identity provider's sign-in page, into the organization when one is named, and comes back here signed in.",
      run: async (p) => {
        const issuer = p.flags.issuer as string | undefined
        await p.out("signing in...\n")
        await auth.login({ ...(issuer ? { issuer } : {}), ...(p.args[0] ? { organization: p.args[0] } : {}) })
      },
    }),
    defineCommand({
      name: "logout",
      summary: "sign out",
      usage: "logout",
      flags: {},
      run: async (p) => {
        if (!auth.principal) {
          await p.err("logout: not signed in\n")
          return 1
        }
        await auth.logout()
        await p.out("signed out\n")
      },
    }),
    defineCommand({
      name: "whoami",
      summary: "print who is signed in",
      usage: "whoami",
      flags: {},
      manual: "Prints the signed-in person's name, email, and organization, from the identity provider's ID token.",
      run: async (p) => {
        const c = auth.principal
        if (!c) {
          await p.out(auth.error ? `not signed in: ${auth.error}\n` : "not signed in\n")
          return 1
        }
        const lines = [
          ["name", c.name],
          ["email", c.email],
          ["organization", c.org_name ?? c.org_id],
          ["subject", c.sub],
          ["issuer", c.iss],
        ].filter(([, v]) => typeof v === "string" && v !== "")
        await p.out(lines.map(([k, v]) => `${k as string}: ${v as string}\n`).join(""))
      },
    }),
  ]
}
