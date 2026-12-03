// Packs riteshjs-nvim, installs the tarball in a temp project, checks the
// assets are inside, and imports it the way a consumer would.
import { execFileSync } from "node:child_process"
import { mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"

const pkgDir = resolve(import.meta.dirname, "..")
const work = mkdtempSync(join(tmpdir(), "riteshjs-nvim-pack-"))
try {
  const out = execFileSync("npm", ["pack", "--json", "--pack-destination", work], { cwd: pkgDir, encoding: "utf8" })
  const [{ filename, files }] = JSON.parse(out)
  const paths = new Set(files.map((f) => f.path))
  for (const want of ["dist/index.js", "dist/index.d.ts", "assets/nvim.js", "assets/nvim.wasm", "assets/nvim.data", "assets/worker.js", "assets/isolate.js", "assets/LICENSE-neovim", "assets/LICENSE-dracula.nvim", "LICENSE", "README.md"]) {
    if (!paths.has(want)) throw new Error(`tarball is missing ${want}`)
  }
  writeFileSync(join(work, "package.json"), JSON.stringify({ name: "consumer", private: true, type: "module" }))
  execFileSync("npm", ["install", "--no-audit", "--no-fund", "--silent", "--legacy-peer-deps", join(work, filename)], { cwd: work, stdio: "inherit" })
  const probe = `
    const m = await import("riteshjs-nvim")
    const names = m.nvimCommands({ base: "/nvim/" }).map((c) => c.name).join()
    if (names !== "nvim,vim,vi,neovim") throw new Error("nvimCommands: " + names)
    if (m.notation("\\x1b[A") !== "<Up>") throw new Error("notation")
    const { createRequire } = await import("node:module")
    createRequire(import.meta.url).resolve("riteshjs-nvim/assets/worker.js")
    console.log("pack smoke ok: " + ${JSON.stringify(filename)})
  `
  execFileSync("node", ["--input-type=module", "-e", probe], { cwd: work, stdio: "inherit" })
} finally {
  rmSync(work, { recursive: true, force: true })
}
