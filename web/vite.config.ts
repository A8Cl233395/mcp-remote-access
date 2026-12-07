import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { defineConfig, loadEnv } from 'vite'
import vue from '@vitejs/plugin-vue'
import { viteSingleFile } from 'vite-plugin-singlefile'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const repoRoot = path.resolve(__dirname, '..')
const target = process.env.WEB_TARGET === 'linux-gui' ? 'linux-gui' : 'turnstile'

function deriveExchangeUrl(env: Record<string, string>): string {
  const explicit = (env.TURNSTILE_EXCHANGE_URL || env.VITE_RELAY_EXCHANGE_URL || '').trim()
  if (explicit) return explicit

  const server = (env.DEFAULT_SERVER || env.DEFAULT_SERVER_ADDR || env.MCP_SERVER_ADDR || '').trim()
  if (!server) return ''

  const withScheme = server.includes('://') ? server : `https://${server}`
  return `${withScheme.replace(/\/+$/, '')}/auth/turnstile/exchange`
}

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, repoRoot, '')
  const siteKey = (env.TURNSTILE_SITE_KEY || env.VITE_TURNSTILE_SITE_KEY || '').trim()
  const exchangeUrl = deriveExchangeUrl(env)

  return {
    root: path.resolve(__dirname, target),
    envDir: repoRoot,
    plugins: [vue(), viteSingleFile()],
    define: {
      __BUILD_TURNSTILE_SITE_KEY__: JSON.stringify(siteKey),
      __BUILD_RELAY_EXCHANGE_URL__: JSON.stringify(exchangeUrl),
    },
    build: {
      outDir: path.resolve(__dirname, 'dist', target),
      emptyOutDir: true,
      assetsInlineLimit: 100_000_000,
      cssCodeSplit: false,
    },
  }
})
