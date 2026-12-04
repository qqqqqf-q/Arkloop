import solidPlugin from "@opentui/solid/bun-plugin"
import { parseArgs } from "node:util"

const platformMap: Record<string, string> = {
  darwin: "darwin",
  linux: "linux",
  win32: "windows",
}

const archMap: Record<string, string> = {
  arm64: "arm64",
  x64: "x64",
}

const { values } = parseArgs({
  options: {
    platform: { type: "string", default: process.platform },
    arch: { type: "string", default: process.arch },
    outfile: { type: "string", default: "arkloop-tui" },
  },
  strict: true,
})

const platform = platformMap[values.platform]
const arch = archMap[values.arch]

if (!platform || !arch) {
  throw new Error(`unsupported compile target: ${values.platform}/${values.arch}`)
}

const result = await Bun.build({
  entrypoints: ["./index.tsx"],
  target: "bun",
  outdir: ".",
  plugins: [solidPlugin],
  compile: {
    target: `bun-${platform}-${arch}`,
    outfile: values.outfile,
  },
})

if (!result.success) {
  for (const log of result.logs) {
    const level = log.level.toUpperCase()
    const message = log.message.trim()
    process.stderr.write(`[${level}] ${message}\n`)
  }
  process.exit(1)
}
