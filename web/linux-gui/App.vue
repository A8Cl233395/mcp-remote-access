<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'

interface GUIState {
  key: string
  status: string
  error: string
  errorSeq: number
  saveFile: boolean
  serverAddr?: string
  turnstileEnabled?: boolean
  authMode?: 'key' | 'temp' | ''
  tempTokenExpiresAt?: number
  authInProgress?: boolean
}

const key = ref('')
const saveFile = ref(false)
const status = ref('Loading...')
const error = ref('')
const serverAddr = ref('')
const turnstileEnabled = ref(false)
const authMode = ref<'key' | 'temp' | ''>('')
const tempTokenExpiresAt = ref(0)
const authInProgress = ref(false)

const errorModalOpen = ref(false)
const errorModalMsg = ref('')
const exitModalOpen = ref(false)
const isExiting = ref(false)
const exited = ref(false)

let userChangedSaveFile = false
let lastShownErrorSeq = 0
let heartbeatTimer: number | undefined
let stateTimer: number | undefined

const statusClass = computed(() => {
  if (error.value) return 'status error'
  if (status.value.startsWith('Connected')) return 'status ok'
  return 'status'
})

const tempTokenLabel = computed(() => {
  if (authMode.value !== 'temp' || !tempTokenExpiresAt.value) return ''
  const d = new Date(tempTokenExpiresAt.value * 1000)
  return `Temporary Auth active · expires ${d.toLocaleString()}`
})

function showErrorModal(msg: string) {
  errorModalMsg.value = msg
  errorModalOpen.value = true
}

function closeErrorModal() {
  errorModalOpen.value = false
}

async function onSaveFileChange() {
  userChangedSaveFile = true
  if (!saveFile.value && !isExiting.value) {
    try {
      await fetch('/api/save-file', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ saveFile: false }),
      })
    } catch {
      // ignore
    }
  }
}

async function loadState() {
  if (isExiting.value) return
  try {
    const r = await fetch('/api/state')
    const d: GUIState = await r.json()
    if (!key.value && d.key) {
      key.value = d.key
    }
    if (!userChangedSaveFile && typeof d.saveFile === 'boolean') {
      saveFile.value = d.saveFile
    }
    if (d.serverAddr) {
      serverAddr.value = d.serverAddr
    }
    turnstileEnabled.value = Boolean(d.turnstileEnabled)
    authMode.value = d.authMode || ''
    tempTokenExpiresAt.value = d.tempTokenExpiresAt || 0
    authInProgress.value = Boolean(d.authInProgress)
    status.value = d.status || 'Idle'
    error.value = d.error || ''
    if (d.error && d.errorSeq && d.errorSeq > lastShownErrorSeq) {
      lastShownErrorSeq = d.errorSeq
      showErrorModal(d.error)
    }
  } catch {
    if (!isExiting.value) {
      status.value = 'Client stopped or disconnected'
    }
  }
}

async function sendHeartbeat() {
  if (isExiting.value) return
  try {
    await fetch('/api/heartbeat', { method: 'POST' })
  } catch {
    // ignore
  }
}

async function connectNow() {
  if (isExiting.value) return
  closeErrorModal()
  await fetch('/api/connect', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ key: key.value, saveFile: saveFile.value }),
  })
  await loadState()
}

async function startTurnstileAuth() {
  if (isExiting.value || authInProgress.value) return
  closeErrorModal()
  authInProgress.value = true
  try {
    await fetch('/api/turnstile-auth', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ saveFile: saveFile.value }),
    })
  } catch {
    // ignore
  }
  await loadState()
}

async function confirmExit() {
  if (isExiting.value) return
  exitModalOpen.value = false
  isExiting.value = true
  status.value = 'Exiting...'
  try {
    await fetch('/api/exit', { method: 'POST' })
  } catch {
    // ignore
  }
  window.setTimeout(() => {
    window.close()
    exited.value = true
  }, 200)
}

function handlePageHide() {
  if (isExiting.value) return
  if (navigator.sendBeacon) {
    navigator.sendBeacon('/api/exit')
  } else {
    fetch('/api/exit', { method: 'POST', keepalive: true })
  }
}

onMounted(() => {
  window.addEventListener('pagehide', handlePageHide)
  sendHeartbeat()
  loadState()
  heartbeatTimer = window.setInterval(sendHeartbeat, 1000)
  stateTimer = window.setInterval(loadState, 1000)
})

onBeforeUnmount(() => {
  window.removeEventListener('pagehide', handlePageHide)
  if (heartbeatTimer !== undefined) clearInterval(heartbeatTimer)
  if (stateTimer !== undefined) clearInterval(stateTimer)
})
</script>

<template>
  <main class="page">
    <section v-if="exited" class="panel">
      <header class="panel-header">
        <h1>Client Exited</h1>
      </header>
      <div class="panel-body">
        <p class="muted">The daemon process has been stopped. You can close this window now.</p>
      </div>
    </section>

    <section v-else class="panel">
      <header class="panel-header">
        <h1>MCP Remote Access</h1>
        <div class="sub">{{ serverAddr ? `Relay Server: ${serverAddr}` : 'Remote Agent Control Panel' }}</div>
      </header>

      <div class="panel-body">
        <label for="key" class="field-label">Connection Key</label>
        <input
          id="key"
          v-model="key"
          type="text"
          placeholder="Enter user connection key..."
          @keydown.enter="connectNow"
        />

        <div class="save-row">
          <label class="checkbox-label">
            <input id="saveFile" v-model="saveFile" type="checkbox" @change="onSaveFileChange" />
            Save Login State
          </label>
        </div>

        <div class="btn-row">
          <button type="button" class="btn-primary" @click="connectNow">Connect</button>
          <button
            v-if="turnstileEnabled"
            type="button"
            class="btn-secondary"
            :disabled="authInProgress"
            @click="startTurnstileAuth"
          >
            {{ authInProgress ? 'Verifying...' : 'Quick Auth' }}
          </button>
          <button type="button" class="btn-exit" @click="exitModalOpen = true">Exit</button>
        </div>

        <div v-if="tempTokenLabel" class="temp-bar">
          {{ tempTokenLabel }}
        </div>

        <div :class="statusClass">Status: {{ status }}</div>
      </div>
    </section>
  </main>

  <div v-if="errorModalOpen" class="modal-backdrop open">
    <div class="modal modal-error" role="alertdialog" aria-modal="true" aria-labelledby="errorModalTitle">
      <div class="modal-header" id="errorModalTitle">Connection Error</div>
      <div class="modal-body">{{ errorModalMsg }}</div>
      <div class="modal-actions">
        <button type="button" class="btn-danger" @click="closeErrorModal">OK</button>
      </div>
    </div>
  </div>

  <div v-if="exitModalOpen" class="modal-backdrop open">
    <div class="modal" role="dialog" aria-modal="true" aria-labelledby="exitModalTitle">
      <div class="modal-header" id="exitModalTitle">Exit Client</div>
      <div class="modal-body">Are you sure you want to disconnect and exit?</div>
      <div class="modal-actions">
        <button type="button" class="btn-secondary-sm" @click="exitModalOpen = false">Cancel</button>
        <button type="button" class="btn-danger" @click="confirmExit">Exit</button>
      </div>
    </div>
  </div>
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
  --btn-sec-bg: #e5e5e5;
  --btn-sec-fg: #3b3b3b;
  --btn-sec-hover: #cccccc;
  --input-bg: #ffffff;
  --input-border: #cecece;
  --input-placeholder: #767676;
  --ok-fg: #107c10;
  --ok-border: #107c10;
  --ok-bg: #f2fbf2;
  --error-fg: #c53030;
  --error-border: #f85149;
  --error-bg: #fef2f2;
  --backdrop: rgba(0, 0, 0, 0.35);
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
    --btn-sec-bg: #313131;
    --btn-sec-fg: #cccccc;
    --btn-sec-hover: #3c3c3c;
    --input-bg: #313131;
    --input-border: #3c3c3c;
    --input-placeholder: #989898;
    --ok-fg: #3fb950;
    --ok-border: #3fb950;
    --ok-bg: #16261b;
    --error-fg: #f85149;
    --error-border: #f85149;
    --error-bg: #2a1819;
    --backdrop: rgba(0, 0, 0, 0.6);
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
  align-items: flex-start;
  justify-content: center;
  padding: 36px 16px;
}

.panel {
  width: 100%;
  max-width: 420px;
  background: var(--bg-surface);
  border: 1px solid var(--border);
  border-top: 2px solid var(--accent);
}

.panel-header {
  padding: 18px 20px 14px;
  border-bottom: 1px solid var(--border);
}

h1 {
  margin: 0;
  font-size: 16px;
  font-weight: 600;
  color: var(--fg);
  letter-spacing: -0.01em;
}

.sub {
  margin-top: 4px;
  font-size: 12px;
  color: var(--fg-muted);
  word-break: break-all;
}

.panel-body {
  padding: 18px 20px 20px;
}

.muted {
  margin: 0;
  color: var(--fg-muted);
}

.field-label {
  display: block;
  font-size: 12px;
  font-weight: 600;
  margin-bottom: 6px;
  color: var(--fg);
}

input[type='text'] {
  width: 100%;
  padding: 7px 10px;
  margin-bottom: 14px;
  background: var(--input-bg);
  border: 1px solid var(--input-border);
  color: var(--fg);
  font-size: 13px;
  font-family: inherit;
}

input[type='text']::placeholder {
  color: var(--input-placeholder);
}

input[type='text']:focus {
  outline: 1px solid var(--accent);
  border-color: var(--accent);
}

.save-row {
  margin-bottom: 16px;
}

.checkbox-label {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  color: var(--fg);
  cursor: pointer;
  user-select: none;
}

.checkbox-label input {
  margin: 0;
  accent-color: var(--accent);
  cursor: pointer;
}

.btn-row {
  display: flex;
  gap: 8px;
}

button {
  font-family: inherit;
  font-size: 13px;
  font-weight: 500;
  padding: 7px 14px;
  cursor: pointer;
  border: 1px solid transparent;
}

button:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

.btn-primary {
  flex: 1;
  background: var(--accent);
  border-color: var(--accent);
  color: #ffffff;
}

.btn-primary:hover:not(:disabled) {
  background: var(--accent-hover);
  border-color: var(--accent-hover);
}

.btn-secondary {
  flex: 1;
  background: var(--btn-sec-bg);
  border-color: var(--border-strong);
  color: var(--btn-sec-fg);
}

.btn-secondary:hover:not(:disabled) {
  background: var(--btn-sec-hover);
}

.btn-exit {
  background: transparent;
  border-color: var(--border-strong);
  color: var(--error-fg);
}

.btn-exit:hover {
  background: var(--error-bg);
  border-color: var(--error-border);
}

.temp-bar {
  margin-top: 12px;
  padding: 6px 10px;
  font-size: 12px;
  background: var(--bg-subtle);
  border: 1px solid var(--border);
  border-left: 2px solid var(--accent);
  color: var(--fg);
}

.status {
  margin-top: 14px;
  padding: 9px 12px;
  background: var(--bg-subtle);
  border: 1px solid var(--border);
  border-left: 2px solid var(--border-strong);
  font-size: 12px;
  line-height: 1.5;
  color: var(--fg);
  word-break: break-word;
}

.status.ok {
  background: var(--ok-bg);
  border-left-color: var(--ok-border);
  color: var(--ok-fg);
}

.status.error {
  background: var(--error-bg);
  border-left-color: var(--error-border);
  color: var(--error-fg);
}

.modal-backdrop {
  display: none;
  position: fixed;
  inset: 0;
  background: var(--backdrop);
  align-items: center;
  justify-content: center;
  z-index: 1000;
  padding: 16px;
}

.modal-backdrop.open {
  display: flex;
}

.modal {
  max-width: 380px;
  width: 100%;
  background: var(--bg-surface);
  border: 1px solid var(--border-strong);
  border-top: 2px solid var(--accent);
}

.modal.modal-error {
  border-top-color: var(--error-border);
}

.modal-header {
  padding: 14px 18px 10px;
  font-size: 14px;
  font-weight: 600;
  color: var(--fg);
  border-bottom: 1px solid var(--border);
}

.modal.modal-error .modal-header {
  color: var(--error-fg);
}

.modal-body {
  padding: 14px 18px;
  font-size: 13px;
  color: var(--fg);
  line-height: 1.5;
  word-break: break-word;
  white-space: pre-wrap;
}

.modal-actions {
  padding: 10px 18px 14px;
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  border-top: 1px solid var(--border);
  background: var(--bg-subtle);
}

.btn-secondary-sm {
  background: var(--btn-sec-bg);
  border-color: var(--border-strong);
  color: var(--btn-sec-fg);
  padding: 6px 14px;
}

.btn-secondary-sm:hover {
  background: var(--btn-sec-hover);
}

.btn-danger {
  background: #c53030;
  border-color: #c53030;
  color: #ffffff;
  padding: 6px 14px;
}

.btn-danger:hover {
  background: #a52424;
  border-color: #a52424;
}
</style>
