## Goal

Add a dark / light / system theme toggle to the Web UI navbar, persisted across visits, defaulting to the OS-level `prefers-color-scheme` setting. Uses Bootstrap 5.3's native `data-bs-theme` mechanism — no CSS framework swap required.

## Scope

Single template change plus a self-contained inline script. No new files, no backend changes, no external dependencies, no static asset pipeline.

## Implementation

### 1. `internal/webui/templates/layout.html` — pre-paint theme bootstrap

Insert an inline `<script>` immediately after the opening `<head>` (before the Bootstrap `<link>`) so the theme is applied before first paint and there is no light-mode flash on a dark-preferred load:

```html
<script>
(function () {
  var saved = localStorage.getItem('agentloop-theme');     // 'light' | 'dark' | 'system' | null
  var pref = saved || 'system';
  var resolve = function (p) {
    if (p === 'system') {
      return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
    }
    return p;
  };
  document.documentElement.setAttribute('data-bs-theme', resolve(pref));
  window.__agentloopTheme = { get: function(){return pref;}, resolve: resolve };
})();
</script>
```

The pre-paint script does not read the navbar (the DOM does not exist yet), so the toggle UI is wired up later by a second script at end of `<body>`.

### 2. Navbar dropdown — toggle UI

Replace the existing `bg-dark navbar-dark` classes on `<nav>` (line 21) with theme-agnostic Bootstrap 5.3 classes that respond to `data-bs-theme`:

```html
<nav class="navbar navbar-expand-md bg-body-tertiary border-bottom fixed-top">
```

Bootstrap 5.3 auto-flips `bg-body-tertiary` and link/text colors based on `data-bs-theme`, so the navbar inherits the active theme. The `navbar-dark` modifier is dropped — it forces white text and is now redundant.

Add a small dropdown to the right-hand `<div class="d-flex">` (before the auth controls), rendering three radio-style menu items (Light / Dark / System) plus an icon button:

```html
<div class="dropdown me-2">
  <button class="btn btn-sm btn-outline-secondary dropdown-toggle" type="button"
          id="themeMenu" data-bs-toggle="dropdown" aria-expanded="false"
          aria-label="Toggle theme" title="Toggle theme">
    <span id="theme-indicator" aria-hidden="true">●</span>
  </button>
  <ul class="dropdown-menu dropdown-menu-end" aria-labelledby="themeMenu">
    <li><button type="button" class="dropdown-item" data-theme="light">Light</button></li>
    <li><button type="button" class="dropdown-item" data-theme="dark">Dark</button></li>
    <li><button type="button" class="dropdown-item" data-theme="system">System</button></li>
  </ul>
</div>
```

A check-mark next to the active item is added by the wiring script (below). The single-glyph indicator (`●`) was chosen over emoji to keep the template free of non-ASCII; sun/moon/auto glyphs can be slotted later if desired.

### 3. Bootstrap JS — required for the dropdown

The current layout pulls **htmx** but not Bootstrap's JS bundle, so dropdowns currently would not open. Add the Bootstrap bundle just before `</body>`:

```html
<script src="https://cdn.jsdelivr.net/npm/bootstrap@5.3.3/dist/js/bootstrap.bundle.min.js"
        integrity="sha384-YvpcrYf0tY3lHB60NNkmXc5s9fDVZLESaAA55NDzOxhy9GkcIdslK1eN7N6jIeHz"
        crossorigin="anonymous"></script>
```

(Integrity hash is the canonical one published for `5.3.3`; verify against `getbootstrap.com` at implementation time.)

### 4. Wiring script — end of `<body>`

```html
<script>
(function () {
  var KEY = 'agentloop-theme';
  var pref = localStorage.getItem(KEY) || 'system';

  function apply(p) {
    var resolved = window.__agentloopTheme.resolve(p);
    document.documentElement.setAttribute('data-bs-theme', resolved);
    document.querySelectorAll('[data-theme]').forEach(function (el) {
      el.classList.toggle('active', el.dataset.theme === p);
    });
  }

  document.querySelectorAll('[data-theme]').forEach(function (el) {
    el.addEventListener('click', function () {
      pref = el.dataset.theme;
      localStorage.setItem(KEY, pref);
      apply(pref);
    });
  });

  // Re-resolve when OS preference flips while the page is open and the user
  // is on "system".
  window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', function () {
    if (pref === 'system') apply('system');
  });

  apply(pref);
})();
</script>
```

### 5. Inline `<style>` adjustments (layout.html lines 9–18)

The hard-coded hex colors will look wrong in dark mode (`#b02a37`, `#198754`, `#dc3545`, `#6c757d`). Swap to Bootstrap 5.3 CSS variables that auto-flip:

| Old             | New                          |
| --------------- | ---------------------------- |
| `#b02a37`       | `var(--bs-danger-text-emphasis)` |
| `#6c757d`       | `var(--bs-secondary-color)`  |
| `#198754`       | `var(--bs-success-text-emphasis)` |
| `#dc3545`       | `var(--bs-danger-text-emphasis)` |
| `.build-footer` color | `var(--bs-secondary-color)` |

The `pre` font-size rule is theme-neutral and stays.

## Persistence model

- Key: `localStorage['agentloop-theme']`, values: `'light' | 'dark' | 'system'`.
- Absent key → treated as `'system'` (the spec default).
- No cookie, no server round-trip, no per-user persistence in the DB. A user signing in on a new device gets system default; this matches the issue text ("persisted across visits") read as device-local persistence, which is the standard pattern. Calling this out explicitly so reviewers can flag if account-bound persistence is wanted instead.

## Out of scope (deferring intentionally)

- Per-user server-side preference storage (would require schema changes; not in #147).
- Dark-mode-aware logo/branding assets (none exist today).
- Restyling any per-page templates beyond `layout.html`. The `dashboard.html`, `loop.html`, `issue.html`, etc. use Bootstrap utility classes that already respond to `data-bs-theme`; spot-check during testing and patch any `bg-light`/`text-dark` literals only if visibly broken.

## Test plan

Manual, since the UI is HTML/JS only:

1. `go run ./cmd/agentloop webui` (or whatever the existing run command is — check `cmd/`), open in browser.
2. With OS in light mode → page loads light. Toggle → Dark → page flips, refresh → stays dark. Toggle → System → returns to light.
3. With OS in dark mode → page loads dark with no flash of light content (verified by hard-reload with cache disabled).
4. While on "System", flip the OS theme (macOS: System Settings → Appearance) without reloading → page should flip live.
5. Run through the authenticated dashboard, an issue page, and the loop page in both themes — confirm no unreadable text (white-on-white or black-on-black).
6. `localStorage.removeItem('agentloop-theme')` in devtools, reload → defaults to system.

## Files touched

- `internal/webui/templates/layout.html` — only file modified.

## Risk / rollback

Single-file change, all client-side. Rollback = revert the file. Failure modes are visual only (no data path affected); worst case is a broken dropdown, which still leaves the page readable in whatever theme the pre-paint script picked.
