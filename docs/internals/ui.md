# Web UI

Templates, the page frame, CSS, i18n, client-side helpers in app.js, and their traps.

## Rules

### All UI strings go through `i18n.T(ctx, "key")`

**All UI strings go through `i18n.T(ctx, "key")`** with keys in the English catalog (`internal/web/i18n/en.go`). No raw user-facing literals in templates or handlers. The router's locale middleware puts `requestLocale(r)` into the context with `i18n.WithLocale`: the `krill_lang` cookie (set by `POST /lang` from the Settings language selector) when it holds a supported locale, otherwise the browser's `Accept-Language` (`i18n.MatchAcceptLanguage`), otherwise `i18n.DefaultLocale`. `StartupGate` uses the same function, so the "Krill is starting" page speaks the same language. The catalogs are `en` + `ru` (`internal/web/i18n/en.go`/`ru.go`) with the same keys; keep them in sync.

### UI text is lowercase, in the catalogs themselves

*(2026-11-22)*

Every `en` and `ru` UI value starts lowercase, headings included ("git credentials", "узлы"), as the design mockups write it — not via CSS, so screen readers, copy and both locales get the same text. Proper names and identifiers keep their case (Krill, Telegram, GitHub, S3, HSTS, URLs, env var names), and a new sentence after a period inside a value starts with a capital. Where Go joins two messages into sentences, or for a browser tab title that starts with a page name (not a resource name), wrap it in `i18n.Sentence`. The rule is for the interface only: everything that goes into a real Telegram message (the `tg.*` keys, in both catalogs, and the text `internal/notify` builds) keeps its sentence case, and the digest preview on the notifications page renders that same text unchanged.

### Every form is guarded against double submission

*(2026-09-22)*

`krillGuardForms` in `app.js` gives each boosted form `hx-sync="this:drop"`, because htmx's default queues a second submit and sends it after the first. It also sets an `hx-disabled-elt` list covering the form's submit buttons, including ones tied to it with `form=`. The list uses plain selectors, since htmx splits it on top-level commas and `find` reaches only the first match. A natively submitted form (`hx-boost="false"`, and the confirm dialog's `form.submit()`) is marked busy once by `krillFormBusy`, and a page restored from the back/forward cache is reset. A new form needs nothing extra. The guard doesn't cover two tabs or a retrying client, so a handler whose duplicate is harmful still needs its own server-side guard. Toggles post the state they want (`desiredState`, e.g. `enabled=1`/`0`) instead of flipping the current one, because a duplicate flip undoes the first.

### Conditional application forms (KRL-109)

`loadDraft` reads the app and `expected_revision` together with `api.RuntimeDraft`
under repeatable read, not from the earlier route lookup. Advanced (`#s-res`)
and Variables (`#env-form`) are full forms. POST requires exactly one revision
in the body. `writeDraft` reserves env names or takes the wired Advanced gateway
lock, then locks the numeric tenant chain, checks the URL parents, locks runtime
children and rechecks cookie access. Compare the revision before validating and
saving on that transaction. Missing, malformed, foreign or stale revisions get
an error toast and 303 to the editor, never a replay. Clients must check the
flash or persisted state, not just 303. Without transactions neither editor
can submit. Both pages are uncompressed, `no-store` and excluded from HTMX
history. Back fetches saved state, not unsaved secrets. This does not erase
HTMX snapshots already stored by a previous release in an open tab.

### Conditional domain forms (KRL-074)

The Domains tab renders values and `expected_revision` from a single administrator
snapshot. The exposure form saves only visibility; use the paths form for a full set, or
explicitly confirm the exact host for all paths. Detach requires the exact host as well as
the existing browser confirmation dialog. Cookie authorization, CSRF and the stock gateway
writer lock apply with the Agent API off. Pre-revision and mixed exposure/path forms refuse
without a partial save. The tab is no-store and excluded from HTMX history. Saved status,
failed label sync and unknown save outcome have distinct notices.

### Unsaved changes in a sibling form ask first

*(2026-11-21)*

A domain card holds several small forms (exposure + paths with their own Save, Toggle HTTPS, Make primary, Delete, basic-auth, IP list). Ticking "Open to the internet" and then pressing "Toggle HTTPS" reloaded the page and silently dropped the tick (seen on a live install; reproduced in a dev window). A container marked `data-unsaved-scope` (with `data-unsaved-msg`/`data-unsaved-label`) now gets a capture-phase submit check in `app.js` (`krillFormDirty`): submitting one form while another form in the scope differs from its default values opens the styled confirm, and "continue" re-dispatches with `requestSubmit` (skipping the check once), so htmx and a form's own confirm still run. Only the domain card is a scope so far; mark another multi-form card the same way if it has the same trap.

## Pitfalls

### Tailwind supplies only its preflight

*(2026-11-22)*

`internal/web/styles/input.css` imports `tailwindcss/preflight.css` and is otherwise plain CSS: tokens (light on `:root`, dark on `:root[data-mode="dark"]`, the head script in `shell.templ` sets `data-mode` and `data-choice` (system/light/dark) before first paint; the bar's theme button cycles system → light/dark → system, and on system the stored choice is removed so the page follows `prefers-color-scheme` live again) and base in `@layer base`, the design system in `@layer components`. No utility classes are generated, so a class name in a template never turns into a Tailwind utility. The preflight's `* { margin: 0 }` also removes the `margin: auto` that centres a modal `<dialog>`: `dialog.confirm` sets it back (v0.13.1 showed every confirmation in the top-left corner); a new dialog needs the same. Fonts (Outfit, Onest, JetBrains Mono) are self-hosted under `internal/web/static/fonts/` with their OFL texts. Regenerate with `make css` or `make generate`; `internal/web/static/app.css` is a committed artifact. `app.css` and `app.js` are linked with `?v=web.AssetVersion` (a hash of both), so a browser refetches them after an upgrade. `/static` (`staticHandler` in `internal/server/static.go`) sends a content ETag on every file and `Cache-Control` by kind: `immutable` for a year only for `app.css`/`app.js` with the current `?v=`, 30 days for `fonts/`, `no-cache` (revalidate, 304) for the rest; `docHead` preloads `onest-latin`/`outfit-latin` (and `onest-cyrillic` on the ru UI) so a reload does not flash the fallback font.

### Panel transfer and caching

Both panel routers use the same static handler and page handlers behind the asset gate. `staticHandler` builds gzip copies of embedded JS, CSS and SVG once, with strong ETags over the actual bytes of each representation. `ServeContent` handles conditional requests and HEAD; ranges address the identity file. On those compressible assets, `Range` and `Upgrade` force identity and `no-store`: even a full 200 after a mismatched `If-Range` must not populate the ordinary gzip GET's cache entry. Keep `Vary: Accept-Encoding` even on identity and 304 responses.

`renderPanel` is an explicit opt-in for organization lists, the dashboard, project canvas and topology. The deployments overview, its fragments and the Domains tab use `renderPanelHTML` with an additional check for inline Git credentials. Domains is safe only while `domainProtection` renders Basic Auth usernames via `basicAuthUsernames`, never the stored hashes, and the new-password field stays empty. These responses are `no-store`. Do not enable compression on a page containing secrets, including environment, settings, password, token and connection views. A flash message, upgrade or range disables gzip. There is no compression middleware around streams, downloads, the API or provider routes.

### DOM versions and polling

The 3s deployments poll sends `X-Krill-History`, `X-Krill-Summary` and `X-Krill-Live` from `data-version` on `#deployments-list`, `#deploy-summary` and `#deploy-live`. The 10s canvas poll uses `#canvas-live`. They are hints, never permissions or shared cache keys. After normal authorization and fresh reads, `templates/poll.go` compares short digests of rendered fragments, not application records or logs. Hash only non-secret markup. A credential-bearing Git URL disables the live digest. History and summary use the exact bytes rendered once, so even a change of relative age updates the right part. The live digest includes only the slots the poll can write: a failed Swarm read omits the head and tasks, preserving the pair until recovery.

No hints means a full response. Matching parts need no swap (204 if all match); with unchanged history, `HX-Reswap: none` allows just the changed OOB groups. Keep each live marker **last** in its OOB batch and outside the list. A changed canvas pending dot invalidates both live markers before the writer replaces its own. `htmx:configRequest` reads the current DOM, so a lost response cannot advance the version and Back restores the hints with the markup.

HTMX fires `afterSettle` for each OOB target. `krillSettle` batches these synchronous events in a microtask; polls update just the map, terminal state or form guards and tab overflow. Full navigation and history restoration still run `krillEnhance`. Don't refresh maps on `afterRequest`: 204 and failed polls have no new geometry.

### The page frame lives in `shell.templ`

`Page(Shell)` draws the bar (organization or environment variant, tabs by role and instance gate), the confirm dialog, the toasts (the flash message) and the palette. Inside an environment the organization's tabs do not fit beside the environment's: above 75rem they get a sticky row of their own under the bar (`.orgrow`, 40px, `--orgrow-h`), and at 75rem and below they stay in the bar's menu (`.tab--org` after `.tabs-sep`). Everything placed below the frame uses `--frame-h` (the bar, plus the row when `body:has(> .orgrow)`), not `--bar-h`: the canvas height, the sheet's top, sticky sub-navigation and scroll margins; `html` gets a matching `scroll-padding-top`. `SettingsPage` adds the settings sub-navigation; `Sheet` is the panel over a page (`?new=…` or a resource's sheet). An existing resource's sheet (`AppDetail`, `serverSheet`) is `sheet--wide`: full width above 60rem by default, with a head toggle (`sheetActs`, `data-sheet-expand`) back to the compact `--sheet-w` panel; the choice is `krill-sheet=compact` in localStorage, put on `<html data-sheet>` by `themeScript` before the first paint, and the canvas fit subtracts the sheet only when it is compact. Pages use the design system's classes (`sec`, `field`, `pill`, `btn`, `state`, …), not inline styles.

The fixed `.sheet` is above the page (`--z-sticky`) but below both navigation rows. `.bar` sits one level above `.orgrow` (`--z-sticky-nav`) so its organization and environment pickers clear the second row and the sheet. The pickers and collapsed navigation are inside the bar’s stacking context: raising their own `z-index` cannot move them above a sibling of the bar. The palette and scrim stay above the bar (`--z-modal`), and the native confirmation dialog opens in the browser’s top layer.

### Navigation, feedback and history

Projects link each environment directly. Only a project without environments links by its name; the project crumb is text because the project URL otherwise picks the first environment. Project creation opens the first-environment form, and environment creation opens the new environment. `Shell.HideCreate` avoids duplicating the empty-state action or reopening the active creation sheet. Keep the tabs that let people leave a sheet. `OrgTabs` and `SettingsGroups` supply both navigation and the command palette with the same role gates. Search counts the current environment's actions against its limit and excludes only apps actually shown there from the organization results. Changing the query clears old choices immediately, before the debounced response can arrive.

`krillNavigation` shows a progress line and marks the source busy after 180 ms for boosted navigation, not background polls. XHR `loadend` also covers aborts. A newer boosted GET or a history traversal supersedes the previous boosted GET. On the first send, boosted links without an existing sync policy get `hx-sync="this:drop"`: otherwise HTMX queues a repeated click on that link and starts it after a newer choice. Clear its progress immediately and reject its response on the original source's `htmx:beforeOnLoad`, even after the link leaves the DOM. POSTs, search requests and polls are not competing navigations. Action errors and clipboard results use translated messages from `#toasts`, never the response body or copied value. The clipboard fallback must check the boolean result of `execCommand`.

`krillFragment` resolves known sections on initial load, hash changes, body swaps and history restoration, not on polls. Successful form redirects include the section fragment. XHR drops it when following a 303, so `htmx:beforeOnLoad` supplies the anchor before HTMX builds history for a return to the same resource. The sheet measures the sticky jump row for scroll margins because its links can wrap.

`#k-frame` also restores the body class on auth and organization-picker pages. Close transient menus and clear busy state before saving history. HTMX snapshots store markup, not listeners, sockets or the original list of DB-link fields. Settings, Variables, logs and terminals opt out with `hx-history="false"`. Use `refreshOnHistoryMiss` for a fresh document: the history-miss XHR lacks the asset-version header and cannot use the asset gate's refresh response. On `htmx:beforeCleanupElement`, release the element's stream and dispose xterm; a failed navigation must not disconnect the current session. Back never starts an interactive shell on its own.

### Confirm dialogs + log terminals: `app.js` loads ONCE in the layout `<head>` (deferred), NOT per-tab

Destructive forms carry `hx-boost="false"` + `data-confirm` (server-rendered i18n message) and call `krillConfirm(this)` (the `#confirm` dialog; `data-more` adds what is lost, `data-ok` the verb, `data-kind="primary"` a non-destructive button) — native `confirm()` is broken under hx-boost. Log terminals are `<div class="term" data-term-log=...>` (xterm.js/addon-fit.js loaded per tab, lazy); `krillEnhance` (on `DOMContentLoaded`+`htmx:afterSettle`) auto-mounts them and inits the env editor — so do NOT add inline mount calls or per-tab `app.js`. `.term` has an explicit height in CSS, or FitAddon computes 0 rows on a boosted swap.

### An out-of-band swap needs an explicit `hx-swap-oob="true"`

*(2026-11-25)*

htmx 2 reads `hx-swap-oob` through `getAttribute(...) || getAttribute("data-…")`, so a bare attribute (what templ renders for `hx-swap-oob?={ oob }`) is the empty string, read as "no oob": the element is swapped in with the rest of the response instead. In the deployments poll that left duplicate ids inside the polled list. Use `{ swapOOB(oob)... }` (`templates/app_sheet.go`), which renders `hx-swap-oob="true"`. The canvas status poll's `canvasWhere` and node-chip counts had the bare form too, so on an open canvas "where it runs" and the node counts never followed the 10-second poll (only the badges, written by `ui.StateID` with `"true"`, did); they use `swapOOB` since 2026-11-26. Swap the smallest element that changes: the pending-change dots are per-tab slots (`tab-dot-<tab>`), because replacing the whole tab bar every 3 s would undo the user's sideways scroll of it on a phone.

### A poll response belongs to the page that requested it

The deployments list, app state badge and canvas status polls can outlive a boosted navigation. HTMX 2 looks for out-of-band targets in the request source's root, which may now be a detached subtree even if the new page has the same IDs. `app.js` binds `discardStalePoll` directly to the source at `htmx:beforeRequest`: `htmx:beforeOnLoad` no longer bubbles to the document after removal. Only a detached poll is ignored; missing targets on a live page still signal an error. `scripts/stale-polls.browser.js` exercises all three paths with the vendored HTMX.

### Signals across the panel

Use the light and dark tokens in `input.css` for page, panel, card, raised and selected surfaces. Normal text, including secondary labels, must stay at least 4.5:1 against the actual surface; highlight the selection rather than lowering the opacity of unrelated cards. Filled tabs mark the current page, a 3px underline marks the current sheet tab. Controls have 8px corners and cards 12px. `ui.State` pairs text with the sprite's check, triangle, clock or pause. In the environment picker `idle` can also mean mixed health, so its unlabeled glyph is a neutral ring.

The deployments overview separates configured source, live placement and deployment records. `splitDeployments` takes only a running or failed **head** and the first `done` in the 50 newest summaries out of history. A successful record does not prove which image is live, nor does a failure prove a rollback. Never substitute the configured image for a missing attempt image. The summary sections sit side by side if the sheet has room; compact and phone sheets stack them. Keep `app-runs` outside `deployments-list`: a failed Swarm read must not erase it. The configured source (`app-configured`) refreshes out of band even when Swarm is unavailable. Empty lifecycle forms stay outside the poll for every viewer, so a member promoted while the sheet is open has targets for the admin-only buttons. The canvas pending dot is positioned on the glyph, outside the name flow: its 3s swap cannot move other cards or wires. Eligible older releases keep their individual confirmation forms; the most recent success is restorable only when stopped.

### The sheet head and "runs on" share the deployments poll

On the deployments overview the sheet head's state (`AppStateBadge`) and the "runs on" list (`appRuns`, id `app-runs`) are both refreshed out of band by the deployments tab's 3-second poll (`DeploymentsPoll`), from one Swarm read (`Server.readAppLive` with tasks); the badge does not poll itself there (`AppCtx.headPollURL` is `""`). `ServiceState` and `ServiceTasks` list the tasks in two requests, so a task that starts or stops between them could still put "online" next to a lone "starting" row: `countTasks` recounts the running and failed replicas (and a global service's desired count) from the list the page shows; a replicated service read at zero whose tasks Swarm still wants running (a Start or Stop between the reads) counts those tasks as desired, so "stopped" never sits next to a running row. A service that is not there is not asked for tasks (the daemon answers "not found"); when a read fails, the poll leaves the head and the list as they are rather than show "no running replicas" next to "online". The first render of the tab uses the same read, and its controls and pending markers follow it (`c.App.Status`) rather than the canvas's earlier bulk read. On every other tab and on a deployment's log the badge still polls `…/status`, which uses `readAppLive` without tasks. Until 2026-11-26 the list was rendered once with the page while the head polled itself: a page opened during a restart (the new task "starting") kept that row for hours while the head moved on to "online" (seen on a production install). The first render takes the head's node badge from the same `displayAppStatus` the polls use. The list shows only tasks Swarm wants running (`ServiceTasks` filters `desired-state=running`), so it no longer prints a task's desired state ("→ running" repeated itself on every starting task); during a StartFirst update it shows the serving task and the starting one, ordered by `sortedTasks` (running first, then by node and task ID, so a poll does not reshuffle the rows). A crash loop between attempts lists no task (the next one waits out the restart delay with desired state `ready`): "no running replicas" next to the head's "deploying". The canvas card keeps its own 10-second poll (badge and placement in one response, read by separate Swarm calls), so it can trail the head by up to that period.

### templ component-on-its-own-line gotcha

A `@Component(...)` call inline after text renders as literal `@Component` text. Put component calls on their own node:
```
<div>
  @StatusBadge(status)
</div>
```

### Literal `@` between two templ `{ }` expressions breaks the parser

`@` starts a component-call token anywhere in templ text, not just right after other text — `{ a } @ { b }` fails to parse even though neither `a` nor `b` is a component. Build the whole string as one Go expression instead: `{ a + " @ " + b }` (see `database_detail.templ`'s `dbName @ instanceName` line).

### Service cards: kind plates, signals and the canvas row step

- `ui.KindGlyph` uses violet for apps, teal for storage and neutral for infrastructure. Cards stay quiet on success. `cf-s-app-<id>` marks a failed deployment independently of the service badge; `canvas-notice` links the most recent one unless a clone notice takes precedence. Both slots must exist even when empty and be replaced by `CanvasRefresh` with explicit `swapOOB(true)`. Keep error messages and logs off the canvas.
- An unscaled canvas card is 320px wide and starts at 118px tall (32/21/23px rows, two 7px gaps, 14px vertical padding). `topology.CanvasRow` is 136px. The scripted map adds measured height for wrapped names in each column, shifting subsequent cards, groups and the preview; the narrow list wraps in normal flow. Do not apply these dimensions to the node and topology lanes.
- `canvasWhere` shows the name of one node or a localized count with all names in a title and visually hidden text. The polled `where--2`/`where--3` classes draw one or two layers behind the card, offset 8px right and 5px down per layer without moving wire anchors.
- The canvas wheel handler leaves a horizontal-dominant gesture (no ctrl/meta, no shift) alone, so the browser's two-finger swipe goes back or forward: a single `preventDefault` in the gesture cancels that. The axis is chosen on a gesture's first event and kept until 150ms without wheel events; vertical scroll pans, ctrl/meta zooms, Shift+wheel pans sideways, and a pointer drag pans both ways.
- A map-mode canvas plane stays `visibility: hidden` until `fit()` sets `data-zoomed` (`@media (scripting: enabled) and (min-width: 60.0625rem)`): it used to paint at its CSS place (`.plane`, `.has-sheet .plane`) and then jump, and the wires came after. Without scripts and in the narrow list (where `fit()` returns early) it is never hidden, and `krillMountMaps` shows a plane whose mount failed before the fit. The topology and nodes maps are in the flow and have no such jump.

### Relay client cards have their own layout

In Settings → Krill Link → Clients, `.peer-card` keeps the name, status and
Remove form in one header. The session, certificate expiry and any refusal sit
below it, followed by the full-width service list when present. The shared
`linkServices` markup also renders on the client page; size and wrap its rows
only inside `.peer-card`. The generic `.links li` grid treats a nested list as
another column, and its narrow-screen rules target `.link-src`, so neither
should drive the peer card layout.
