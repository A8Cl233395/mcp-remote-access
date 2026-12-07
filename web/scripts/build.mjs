import { spawnSync } from 'node:child_process'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const webDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(webDir, '..')

const requested = process.argv[2]
const targets = requested ? [requested] : ['turnstile', 'linux-gui']

const embedDestinations = {
  turnstile: path.join(repoRoot, 'internal', 'relay', 'webdist', 'turnstile.html'),
  'linux-gui': path.join(repoRoot, 'internal', 'agent', 'webdist', 'linux-gui.html'),
}

const viteCli = path.join(webDir, 'node_modules', 'vite', 'bin', 'vite.js')

for (const target of targets) {
  if (!(target in embedDestinations)) {
    console.error(`Unknown web build target: ${target}`)
    process.exit(1)
  }
  console.log(`==> Building web target: ${target}`)
  const res = spawnSync(process.execPath, [viteCli, 'build'], {
    cwd: webDir,
    stdio: 'inherit',
    env: { ...process.env, WEB_TARGET: target },
  })
  if (res.status !== 0) {
    process.exit(res.status ?? 1)
  }

  const builtFile = path.join(webDir, 'dist', target, 'index.html')
  const destFile = embedDestinations[target]
  fs.mkdirSync(path.dirname(destFile), { recursive: true })
  fs.copyFileSync(builtFile, destFile)
  console.log(`    Synced -> ${path.relative(repoRoot, destFile)}`)
}
