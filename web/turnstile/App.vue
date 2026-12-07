<script setup lang="ts">
import { onMounted, ref } from 'vue'

const relayCfg = window.__RELAY_CONFIG__ ?? {}
const siteKey = (relayCfg.siteKey || __BUILD_TURNSTILE_SITE_KEY__ || '').trim()
const exchangeUrl = (relayCfg.exchangeUrl || __BUILD_RELAY_EXCHANGE_URL__ || '/auth/turnstile/exchange').trim()

const params = new URLSearchParams(window.location.search)
const redirectUri = (params.get('redirect_uri') || '').trim()
const state = (params.get('state') || '').trim()
const isCallbackMode = Boolean(redirectUri || state)

function validateLoopbackRedirectURI(raw: string): URL | null {
  try {
    const u = new URL(raw)
    if (u.protocol !== 'http:') return null
    if (u.username || u.password) return null
    const host = u.hostname.toLowerCase()
    if (host !== '127.0.0.1' && host !== 'localhost') return null
    const port = Number(u.port)
    if (!u.port || !Number.isInteger(port) || port < 1 || port > 65535) return null
    return u
  } catch {
    return null
  }
}

const callbackURL = isCallbackMode ? validateLoopbackRedirectURI(redirectUri) : null
const hasValidParams = !isCallbackMode || Boolean(callbackURL && state)

const widgetEl = ref<HTMLElement | null>(null)
const statusText = ref('请完成下方人机验证以获取 24 小时临时访问令牌')
const errorText = ref(relayCfg.error || '')
const submitting = ref(false)
const issuedToken = ref('')
const copied = ref(false)
const copyError = ref('')
const tokenEl = ref<HTMLTextAreaElement | null>(null)
let widgetId: string | undefined

function loadTurnstileScript(): Promise<void> {
  if (window.turnstile) return Promise.resolve()
  return new Promise((resolve, reject) => {
    const existing = document.querySelector<HTMLScriptElement>('script[data-turnstile="1"]')
    if (existing) {
      existing.addEventListener('load', () => resolve())
      existing.addEventListener('error', () => reject(new Error('无法加载 Cloudflare Turnstile 脚本')))
      return
    }
    const script = document.createElement('script')
    script.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit'
    script.async = true
    script.defer = true
    script.dataset.turnstile = '1'
    script.onload = () => resolve()
    script.onerror = () => reject(new Error('无法加载 Cloudflare Turnstile 脚本，请检查网络连接'))
    document.head.appendChild(script)
  })
}

async function submitExchange(token: string) {
  submitting.value = true
  statusText.value = isCallbackMode
    ? '验证通过，正在向 Relay 兑换临时令牌并跳转回客户端...'
    : '验证通过，正在向 Relay 兑换临时令牌...'
  errorText.value = ''
  try {
    const resp = await fetch(exchangeUrl, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json',
      },
      body: JSON.stringify({
        'cf-turnstile-response': token,
      }),
    })
    let data: { ok?: boolean; token?: string; expires_at?: number; error?: string } = {}
    try {
      data = await resp.json()
    } catch {
      // non-JSON response
    }
    if (!resp.ok || !data.ok || !data.token) {
      throw new Error(data.error || `兑换临时令牌失败（HTTP ${resp.status}）`)
    }
    if (callbackURL && state) {
      const target = new URL(callbackURL.toString())
      target.searchParams.set('token', data.token)
      target.searchParams.set('expires_at', String(data.expires_at ?? 0))
      target.searchParams.set('state', state)
      window.location.replace(target.toString())
      return
    }
    issuedToken.value = data.token
    submitting.value = false
    statusText.value = '免密认证成功，请复制下方临时令牌并粘贴回终端客户端'
  } catch (err) {
    submitting.value = false
    errorText.value = err instanceof Error ? err.message : String(err)
  }
}

async function copyToken() {
  if (!issuedToken.value) return
  copyError.value = ''
  tokenEl.value?.focus()
  tokenEl.value?.select()
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(issuedToken.value)
    } else {
      document.execCommand('copy')
    }
    copied.value = true
  } catch {
    try {
      document.execCommand('copy')
      copied.value = true
    } catch {
      copied.value = false
      copyError.value = '自动复制失败，请手动全选上方令牌复制。'
    }
  }
}

function retryWidget() {
  errorText.value = ''
  submitting.value = false
  statusText.value = '请完成下方人机验证'
  if (window.turnstile && widgetId) {
    window.turnstile.reset(widgetId)
  }
}

onMounted(async () => {
  if (errorText.value) {
    return
  }
  if (!hasValidParams) {
    errorText.value = '无效的回调参数（redirect_uri 必须为本地回环地址且需提供 state），请从客户端重新发起免密认证。'
    return
  }
  if (!siteKey) {
    errorText.value = '未配置 Turnstile Site Key，无法发起免密验证。'
    return
  }

  const prefersDark = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches

  try {
    await loadTurnstileScript()
    if (!window.turnstile || !widgetEl.value) {
      throw new Error('Turnstile 初始化失败')
    }
    widgetId = window.turnstile.render(widgetEl.value, {
      sitekey: siteKey,
      theme: prefersDark ? 'dark' : 'light',
      callback: (token: string) => {
        submitExchange(token)
      },
      'error-callback': () => {
        submitting.value = false
        errorText.value = 'Turnstile 验证出错，请点击重试。'
      },
      'expired-callback': () => {
        submitting.value = false
        errorText.value = '验证已过期，请重新完成验证。'
      },
    })
  } catch (err) {
    errorText.value = err instanceof Error ? err.message : String(err)
  }
})
</script>

<template>
  <main class="page">
    <section class="panel">
      <header class="panel-header">
        <div class="title-row">
          <h1>MCP Remote Access</h1>
          <span class="tag">WPS AUTH</span>
        </div>
        <p class="subtitle">限时免密认证</p>
      </header>

      <div class="panel-body">
        <div v-if="errorText" class="notice error" role="alert">
          {{ errorText }}
        </div>
        <div v-else-if="issuedToken" class="notice ok">
          {{ statusText }}
        </div>
        <div v-else class="notice info">
          {{ statusText }}
        </div>

        <div v-if="!issuedToken && !relayCfg.error && hasValidParams && siteKey" class="notice warn">
          请等待放行免密验证后再进行验证，如果你不知道是否已经放行请勿点击。
        </div>

        <div v-if="issuedToken" class="token-wrap">
          <textarea
            ref="tokenEl"
            class="token-box"
            rows="2"
            readonly
            :value="issuedToken"
            @click="($event.target as HTMLTextAreaElement).select()"
          ></textarea>
          <button type="button" class="btn-primary btn-copy" :class="{ copied }" @click="copyToken">
            <svg
              v-if="copied"
              class="btn-icon"
              viewBox="0 0 16 16"
              fill="none"
              stroke="currentColor"
              stroke-width="2"
              stroke-linecap="square"
              stroke-linejoin="miter"
              aria-hidden="true"
            >
              <path d="M3 8.5 6.5 12 13 4.5" />
            </svg>
            <svg
              v-else
              class="btn-icon"
              viewBox="0 0 16 16"
              fill="none"
              stroke="currentColor"
              stroke-width="1.4"
              aria-hidden="true"
            >
              <rect x="5.5" y="5.5" width="8" height="8" />
              <path d="M10.5 5.5V2.5h-8v8h3" />
            </svg>
            <span>{{ copied ? '已复制' : '复制令牌' }}</span>
          </button>
          <div v-if="copyError" class="copy-err">{{ copyError }}</div>
        </div>

        <div v-else-if="!relayCfg.error && hasValidParams && siteKey" class="widget-wrap">
          <div ref="widgetEl"></div>
        </div>

        <div v-if="errorText && !issuedToken && !relayCfg.error && hasValidParams && siteKey" class="actions">
          <button type="button" class="btn-primary" @click="retryWidget">重试验证</button>
        </div>
      </div>

      <footer class="panel-footer">
        <template v-if="isCallbackMode">
          认证成功后将自动返回本地客户端，令牌仅保存在服务端内存中，离线满 24 小时自动销毁。
        </template>
        <template v-else>
          认证成功后页面将显示临时令牌，请复制并粘贴回终端客户端；令牌仅保存在服务端内存中，离线满 24 小时自动销毁。
        </template>
      </footer>
    </section>
  </main>
</template>

<style>
:root {
  --bg-canvas: #f8f8f8;
  --bg-surface: #ffffff;
  --bg-subtle: #f8f8f8;
  --border: #e5e5e5;
  --border-strong: #cecece;
  --fg: #3b3b3b;
  --fg-muted: #767676;
  --accent: #005fb8;
  --accent-hover: #0258a8;
  --badge-bg: #e5e5e5;
  --badge-fg: #3b3b3b;
  --error-fg: #c53030;
  --error-border: #f85149;
  --error-bg: #fef2f2;
  --warn-fg: #8f5c00;
  --warn-border: #bf8803;
  --warn-bg: #fff8e6;
  --ok-fg: #107c10;
}

@media (prefers-color-scheme: dark) {
  :root {
    --bg-canvas: #181818;
    --bg-surface: #1f1f1f;
    --bg-subtle: #202020;
    --border: #2b2b2b;
    --border-strong: #3c3c3c;
    --fg: #cccccc;
    --fg-muted: #9d9d9d;
    --accent: #0078d4;
    --accent-hover: #026ec1;
    --badge-bg: #313131;
    --badge-fg: #cccccc;
    --error-fg: #f85149;
    --error-border: #f85149;
    --error-bg: #2a1819;
    --warn-fg: #e5c07b;
    --warn-border: #cca700;
    --warn-bg: #2b2416;
    --ok-fg: #3fb950;
  }
}

* {
  box-sizing: border-box;
  border-radius: 0;
}

body {
  margin: 0;
  font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif;
  background: var(--bg-canvas);
  color: var(--fg);
  font-size: 13px;
  line-height: 1.5;
  -webkit-font-smoothing: antialiased;
}

.page {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px 16px;
}

.panel {
  width: 100%;
  max-width: 420px;
  background: var(--bg-surface);
  border: 1px solid var(--border);
  border-top: 2px solid var(--accent);
}

.panel-header {
  padding: 20px 24px 14px;
  border-bottom: 1px solid var(--border);
}

.title-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

h1 {
  margin: 0;
  font-size: 16px;
  font-weight: 600;
  color: var(--fg);
  letter-spacing: -0.01em;
}

.tag {
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--badge-fg);
  background: var(--badge-bg);
  padding: 2px 6px;
}

.subtitle {
  margin: 4px 0 0;
  font-size: 12px;
  color: var(--fg-muted);
}

.panel-body {
  padding: 20px 24px;
}

.notice {
  padding: 10px 12px;
  font-size: 13px;
  line-height: 1.5;
  margin-bottom: 18px;
  border: 1px solid var(--border);
  border-left: 2px solid var(--accent);
  background: var(--bg-subtle);
  color: var(--fg);
  word-break: break-word;
}

.notice.error {
  border-left-color: var(--error-border);
  background: var(--error-bg);
  color: var(--error-fg);
}

.notice.ok {
  border-left-color: var(--ok-fg);
  color: var(--ok-fg);
}

.notice.warn {
  border-left-color: var(--warn-border);
  background: var(--warn-bg);
  color: var(--warn-fg);
}

.token-wrap {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.token-box {
  width: 100%;
  padding: 10px 12px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  line-height: 1.5;
  color: var(--fg);
  background: var(--bg-subtle);
  border: 1px solid var(--border-strong);
  word-break: break-all;
  resize: none;
  outline: none;
}

.btn-copy {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
}

.btn-copy.copied {
  background: var(--ok-fg);
  border-color: var(--ok-fg);
}

.btn-copy.copied:hover {
  background: var(--ok-fg);
  border-color: var(--ok-fg);
}

.btn-icon {
  width: 14px;
  height: 14px;
  flex-shrink: 0;
}

.copy-err {
  font-size: 12px;
  color: var(--error-fg);
}

.widget-wrap {
  display: flex;
  justify-content: center;
  min-height: 68px;
  margin-bottom: 8px;
}

.actions {
  margin-top: 12px;
}

.btn-primary {
  width: 100%;
  background: var(--accent);
  color: #ffffff;
  border: 1px solid var(--accent);
  padding: 8px 16px;
  font-size: 13px;
  font-weight: 500;
  cursor: pointer;
}

.btn-primary:hover {
  background: var(--accent-hover);
  border-color: var(--accent-hover);
}

.panel-footer {
  padding: 12px 24px;
  border-top: 1px solid var(--border);
  background: var(--bg-subtle);
  font-size: 12px;
  color: var(--fg-muted);
  line-height: 1.45;
}
</style>
