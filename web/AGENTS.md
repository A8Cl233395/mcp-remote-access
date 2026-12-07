# Web UI Guidelines (`web/`)

All frontend pages in `web/` (`turnstile`, `linux-gui`, and any future single-file embedded pages) must follow these visual and engineering rules.

## Visual Language & Color Palette

Reference the official VS Code Modern themes:
- **Dark Modern**: https://github.com/microsoft/vscode/blob/main/extensions/theme-defaults/themes/dark_modern.json
- **Light Modern**: https://github.com/microsoft/vscode/blob/main/extensions/theme-defaults/themes/light_modern.json

Support both light and dark modes automatically via CSS custom properties and `@media (prefers-color-scheme: dark)`.

### Core Color Tokens

| Role | Light Modern (`:root`) | Dark Modern (`prefers-color-scheme: dark`) |
| :--- | :--- | :--- |
| Page Canvas (`--bg-canvas`) | `#f8f8f8` | `#181818` |
| Panel / Surface (`--bg-surface`) | `#ffffff` | `#1f1f1f` |
| Subtle / Header / Footer (`--bg-subtle`) | `#f8f8f8` | `#202020` |
| Border (`--border`) | `#e5e5e5` | `#2b2b2b` |
| Strong Border / Input (`--border-strong`) | `#cecece` | `#3c3c3c` |
| Primary Foreground (`--fg`) | `#3b3b3b` | `#cccccc` |
| Muted Foreground (`--fg-muted`) | `#767676` | `#9d9d9d` |
| Accent / Primary Action (`--accent`) | `#005fb8` | `#0078d4` |
| Accent Hover (`--accent-hover`) | `#0258a8` | `#026ec1` |
| Badge Surface / Text | `#e5e5e5` / `#3b3b3b` | `#313131` / `#cccccc` |
| Success (`--ok`) | `#107c10` | `#3fb950` |
| Error Text / Border / Bg | `#c53030` / `#f85149` / `#fef2f2` | `#f85149` / `#f85149` / `#2a1819` |

## Geometry & Style Rules

1. **Zero Border Radius**: Never use rounded corners (`* { border-radius: 0; }`). Panels, buttons, inputs, notices, badges, code blocks, and modals must all have sharp `0` corners.
2. **Clean & Concise**:
   - Keep layouts compact, functional, and uncluttered.
   - Use crisp `1px` borders (and optional `2px` accent/status edge strips) instead of heavy drop shadows, glassmorphism, or gradients.
   - Use system UI sans-serif fonts (`-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif`) and monospace fonts for tokens/keys/commands.
   - Avoid unnecessary animations or decorative graphics.

## Build & Sync

Pages in `web/` are built with Vite + Vue 3 + `vite-plugin-singlefile` into standalone HTML files and synced into Go `//go:embed` targets:

```bash
cd web
npm run build
```

- `web/dist/turnstile/index.html` -> `internal/relay/webdist/turnstile.html`
- `web/dist/linux-gui/index.html` -> `internal/agent/webdist/linux-gui.html`
