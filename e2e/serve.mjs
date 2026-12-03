// Serves the demo site as GitHub Pages would: site/index.html plus the
// built bundle under vendor/. For the Playwright tests.
import { createServer } from "node:http"
import { readFile } from "node:fs/promises"
import { extname, join } from "node:path"

const root = new URL("..", import.meta.url).pathname
const routes = {
  "/": join(root, "site/index.html"),
  "/index.html": join(root, "site/index.html"),
  "/vendor/rite.bundle.min.js": join(root, "packages/ritesh/dist/rite.bundle.min.js"),
  "/vendor/rite.css": join(root, "packages/ritesh/dist/rite.css"),
  "/vendor/jq.js": join(root, "packages/ritesh/dist/jq.js"),
  "/vendor/jq-worker.js": join(root, "packages/ritesh/dist/jq-worker.js"),
  "/vendor/jq.wasm": join(root, "packages/ritesh/dist/jq.wasm"),
}
const types = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".wasm": "application/wasm", ".data": "application/octet-stream" }
// The nvim test page: ESM builds of both packages and nvim's assets, served cross-origin isolated.
routes["/nvim.html"] = join(root, "e2e/nvim.html")
const prefixes = [
  ["/esm/", join(root, "packages/ritesh/dist/")],
  ["/nvim-esm/", join(root, "packages/nvim/dist/")],
  ["/nvim/", join(root, "packages/nvim/assets/")],
]
const resolveFile = (path) => {
  if (routes[path]) return routes[path]
  for (const [prefix, dir] of prefixes) {
    if (!path.startsWith(prefix)) continue
    const file = join(dir, path.slice(prefix.length))
    return file.startsWith(dir) ? file : undefined
  }
  return undefined
}
const port = Number(process.env.PORT ?? 4178)
createServer(async (req, res) => {
  const path = new URL(req.url ?? "/", "http://x").pathname
  const file = resolveFile(path)
  if (!file) { res.writeHead(404).end(); return }
  let body
  try {
    body = await readFile(file)
  } catch {
    res.writeHead(404).end()
    return
  }
  const isolated = path === "/nvim.html" || prefixes.some(([prefix]) => path.startsWith(prefix))
  res.writeHead(200, {
    "Content-Type": types[extname(file)] ?? "application/octet-stream",
    ...(isolated ? { "Cross-Origin-Opener-Policy": "same-origin", "Cross-Origin-Embedder-Policy": "require-corp" } : {}),
  })
  res.end(body)
}).listen(port, "127.0.0.1", () => { console.log(`serving on ${port}`) })
