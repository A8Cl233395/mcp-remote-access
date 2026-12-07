/// <reference types="vite/client" />

declare const __BUILD_TURNSTILE_SITE_KEY__: string
declare const __BUILD_RELAY_EXCHANGE_URL__: string

declare module '*.vue' {
  import type { DefineComponent } from 'vue'
  const component: DefineComponent<{}, {}, any>
  export default component
}

interface RelayConfig {
  siteKey?: string
  exchangeUrl?: string
  error?: string
}

interface Window {
  __RELAY_CONFIG__?: RelayConfig
  turnstile?: {
    render: (
      container: HTMLElement | string,
      options: {
        sitekey: string
        theme?: 'light' | 'dark' | 'auto'
        callback?: (token: string) => void
        'error-callback'?: () => void
        'expired-callback'?: () => void
      }
    ) => string
    reset: (widgetId?: string) => void
  }
}
