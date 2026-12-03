import { defineConfig } from "tsdown"

export default defineConfig({
  entry: { index: "src/index.ts" },
  format: "esm",
  platform: "browser",
  target: "es2023",
  // Types come from the built riteshjs, not its sources (tsconfig.json maps those for lint and tests).
  dts: { tsconfig: "tsconfig.build.json" },
  tsconfig: "tsconfig.build.json",
  clean: true,
  sourcemap: true,
  deps: { alwaysBundle: ["msgpackr"], neverBundle: ["riteshjs"] },
  banner: "/*! riteshjs-nvim | MIT | Copyright (c) 2026 Jarrod Baumann | bundles msgpackr (MIT) and dracula.nvim (MIT); Neovim (Apache-2.0) ships in assets/ */",
})
