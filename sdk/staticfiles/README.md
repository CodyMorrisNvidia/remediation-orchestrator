# Frontend Architecture

Statics are built with [Vite](https://vite.dev/guide/) — configuration lives in [`vite.config.ts`](vite.config.ts).

Client-side JS is a mix: some pages use **vanilla JS/TS** (e.g. [`bundle.js`](bundle.js), [`charts/`](charts/)), while others use **React** (e.g. [`maestro_repl.jsx`](maestro_repl.jsx)). Prefer using HTML/CSS/vanilla JS/TS over React unless requiring highly interactive components.

Pages are server-rendered via Go's `html/template`, served by the backend binary ([`//cmd/maestro`](../../cmd/maestro/)). The shared layout and template helpers live in [`htmlutil/`](../../sdk/htmlutil/) ([`layout.html`](../../sdk/htmlutil/layout/layout.html)). Individual page templates live alongside their module (e.g. `modules/*/templates/`).

### NVIDIA Elements

UI components use [NVIDIA Elements](https://github.com/NVIDIA/elements) (`nve-*` web components). These are registered globally in [`global_web_components.ts`](global_web_components.ts) and available in any template without additional imports. Consult the installed component definitions and types when writing frontend code.

## Development

Start the Vite dev server:

```sh
bazel run //sdk/staticfiles:dev
```

**Docker Compose (maestro-vite service)**  
When Remediation Orchestrator runs on the host, you can use the **maestro-vite** service in [`docker-compose.yml`](../../docker-compose.yml) so you don't run the dev server manually. It is **optional** (profile `frontend`): it does not start with a plain `up`. Run from repo root:

```sh
# Start dependencies only (no Vite)
docker compose -f docker-compose.yml up

# Start dependencies and maestro-vite
docker compose -f docker-compose.yml --profile frontend up
```

- The container mounts the workspace and your `~/.npmrc` (for private registry auth). It runs `pnpm install` then Vite.
- **Env vars** are passed through from the host; defaults apply when unset:
  - `MAESTRO_FRONTEND_DEV_SERVER_HOST` (default: `localhost`) — host for the Vite server (CORS and Remediation Orchestrator's dev server URL).
  - `MAESTRO_FRONTEND_DEV_SERVER_PORT` (default: `5173`) — port for the Vite server.
  - `VITE_CORS_ORIGIN` (optional) — origin(s) to allow for CORS, e.g. `http://myhost:6787` or comma-separated list. If unset, `localhost` and `127.0.0.1` with any port are allowed.
- Set the same `MAESTRO_FRONTEND_DEV_SERVER_*` (or rely on defaults) where you run Remediation Orchestrator so the backend points at the Vite container.
- To apply changed env vars to the container, recreate only the Vite service:  
  `docker compose -f docker-compose.yml up -d --force-recreate maestro-vite`

The Remediation Orchestrator Go backend must be running simultaneously (e.g. via `ibazel`). The backend detects the dev server via `MAESTRO_FRONTEND_DEV_SERVER_PORT` (see [`config.go`](../../config/config.go)) and injects the Vite client into [`layout.html`](../../sdk/htmlutil/layout/layout.html). If the dev server isn't running, a red error banner appears in the browser.

In dev mode, Vite provides **HMR** (Hot Module Replacement) — CSS and React component changes reflect instantly without a full page reload. Non-HMR-eligible changes (e.g. vanilla JS/TS) trigger a full reload automatically. Source maps are enabled by default for in-browser debugging.

## Production Build

```sh
bazel build //sdk/staticfiles:frontend
```

The prod build differs from dev in several ways:

- **Output**: hashed filenames under `dist/assets/` resolved at runtime via Vite's [manifest](https://vite.dev/guide/backend-integration) (see [`manifest.go`](manifest.go), [`static.go`](static.go))
- **Compression**: gzip + brotli pre-compressed variants via `vite-plugin-compression2`
- **OCI layer**: the `dist/` tree is packaged into a separate OCI layer at `/var/static` (see [`static_layer` in `BUILD.bazel`](../../cmd/maestro/BUILD.bazel)), keeping it independent of the Go binary layer
- **Bundle analysis**: the regular build skips it because calculating per-module gzip and Brotli sizes adds substantial build time. `show-bundle-report` builds a separate analyzed bundle and opens the report:

  ```sh
  bazel run //sdk/staticfiles:show-bundle-report
  ```

### Testing the prod bundle locally

Use `docker-compose-maestro.yml` to run the full OCI image against local dependencies:

```sh
bazel run //cmd/maestro:maestro.image.local_load
docker compose -f docker-compose.yml -f docker-compose-maestro.yml up maestro
# Visit http://localhost:6887
```

See [`docker-compose-maestro.yml`](../../docker-compose-maestro.yml) for details.

## UI Tests

UI tests (Playwright) always run against the **production build**, not the dev server. The test harness sets `staticfiles.StaticDir` to the built `dist/` artifact. Tests and config live in [`ui-test/`](../../ui-test/):

```sh
bazel test //ui-test
```

## Reusing frontend components

The `//sdk/staticfiles:package` Bazel target provides the source package
`@nvidia/remediation-orchestrator-frontend`. It is built from the same source
revision as the consuming workspace's Remediation Orchestrator dependency and
is not published to an npm registry. Vite compiles its TypeScript and JSX with
the consuming application.

Link the package from the consuming Bazel package, replacing `@nv_maestro` with
the repository's module name in that workspace:

```starlark
load("@aspect_rules_js//npm:defs.bzl", "npm_link_package")

npm_link_package(
    name = "node_modules/@nvidia/remediation-orchestrator-frontend",
    root_package = "path/to/application",
    src = "@nv_maestro//sdk/staticfiles:package",
)
```

Include that link in the Vite and TypeScript targets' inputs. The package
propagates its existing frontend npm dependencies through Bazel. The consuming
application also supplies its own React dependencies; configure Vite's
`resolve.dedupe` with `react`, `react-dom`, and `chart.js` so shared components
use the application's instances.

Use the exported entry points:

```tsx
import { TagsInput } from '@nvidia/remediation-orchestrator-frontend/components/TagsInput'
import ThemeSwitcher from '@nvidia/remediation-orchestrator-frontend/components/ThemeSwitcher'
import { ChartLegend } from '@nvidia/remediation-orchestrator-frontend/components/charts/ChartLegend'
import { formatBound } from '@nvidia/remediation-orchestrator-frontend/charts/chart-utils'
import '@nvidia/remediation-orchestrator-frontend/styles.css'
```

The `components/*` export selects TSX components, including nested chart
components. The `charts/*` export selects chart utility and type modules.
Include `@nvidia/remediation-orchestrator-frontend/types` in TypeScript's
`compilerOptions.types` for the shared custom-element and browser declarations.

The stylesheet requires the Tailwind Vite plugin and scans the shared
components. Add explicit Tailwind `@source` directives for the consuming
application's templates: Tailwind does not automatically scan npm dependencies.
Custom elements also require their runtime registrations, as in the main
application; importing TypeScript declarations does not register them.

The package's internal directories are implementation details. Consumers do
not need source-path aliases or paths into Bazel output directories.
Use the build helper below to extend the shared application itself.

`//sdk/frontend_consumer:bundle_test` builds a separate consumer and
checks its generated JavaScript and extracted component styles.

## Extending the shared application

The `/vite` export provides `createFrontendConfig(env, options)` for applications
that build the shared frontend together with their own entries. It is native
JavaScript with TypeScript declarations so Vite can load it from a linked package
without transpiling dependencies. Importing it does not install packages or read
the standalone application's development environment variables.

```ts
import { defineConfig, mergeConfig } from 'vite'
import { resolve } from 'node:path'
import { createFrontendConfig } from '@nvidia/remediation-orchestrator-frontend/vite'

export default defineConfig((env) => {
    return mergeConfig(
        createFrontendConfig(env, {
            entries: {
                'extensions/status.tsx': resolve(__dirname, 'status.tsx'),
            },
            tailwindSources: [resolve(__dirname, 'templates/**/*.html')],
        }),
        { build: { outDir: resolve(__dirname, 'dist') } }
    )
})
```

Entry values and Tailwind source paths must be absolute; Tailwind paths can
include globs. Entry names must be relative JavaScript or TypeScript filenames
and cannot replace shared entries. The shared application's existing manifest
keys, such as `bundle.js` and `charts/index.ts`, remain available. Additional
entries gain manifest keys matching their configured names, while the original
manifest graph is preserved for stylesheet lookup.

In this example, templates use `extensions/status.tsx` with the existing
`staticBundle` and `staticEntry` helpers. The same name resolves at
`/extensions/status.tsx` in the dev server. Output assets still have content
hashes. Additional Vite settings, including deployment-specific server options,
can be supplied with `mergeConfig`.

Include the linked package, consumer source files, and every template matched by
`tailwindSources` in the Bazel Vite target's inputs. The package includes the
shared template sources for Tailwind scanning. Use `//sdk/frontend_consumer` as
a build example; its `extension_test` checks a combined production build and the
corresponding development entry URL.
