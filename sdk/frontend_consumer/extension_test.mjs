// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import process from 'node:process'
import { createServer, mergeConfig } from 'vite'

// Importing the reusable helper must not run the standalone pnpm setup.
process.env.BUILD_WORKSPACE_DIRECTORY = '/unused-consumer-workspace'
delete process.env.PNPM_BIN
const { createFrontendConfig } =
    await import('@nvidia/remediation-orchestrator-frontend/vite')
delete process.env.BUILD_WORKSPACE_DIRECTORY

const directory = resolve(process.argv[2])
const manifest = JSON.parse(
    await readFile(resolve(directory, '.vite/manifest.json'), 'utf8')
)
for (const key of [
    'bundle.js',
    'global_web_components.ts',
    'charts/index.ts',
    'tailwind.css',
]) {
    assert.ok(
        manifest[key],
        `shared application entry must retain its key: ${key}`
    )
}
const entry = manifest['extensions/panel.tsx']
assert.ok(entry?.isEntry, 'the extension must have its configured manifest key')
const javascript = await readFile(resolve(directory, entry.file), 'utf8')
assert.match(javascript, /export\{[^}]*\bas Extension\b/)

async function stylesFor(key, seen = new Set()) {
    if (seen.has(key)) return ''
    seen.add(key)
    const chunk = manifest[key]
    assert.ok(chunk, `manifest import must exist: ${key}`)
    const imports = await Promise.all(
        (chunk.imports || []).map(function importedStyles(name) {
            return stylesFor(name, seen)
        })
    )
    const styles = await Promise.all(
        (chunk.css || []).map(function readStyles(path) {
            return readFile(resolve(directory, path), 'utf8')
        })
    )
    return [...imports, ...styles].join('\n')
}
assert.match(await stylesFor('extensions/panel.tsx'), /chart-legend/)
const tailwind = await readFile(
    resolve(directory, manifest['tailwind.css'].file),
    'utf8'
)
assert.match(
    tailwind,
    /z-index:\s*127/,
    'consumer template classes must be included'
)
for (const selector of [
    '.select-none',
    '.text-orange-600',
    '.mb-density-lg',
    '.font-sans',
]) {
    assert.ok(
        tailwind.includes(selector),
        `shared template style must be included: ${selector}`
    )
}

const extension = resolve(
    dirname(fileURLToPath(import.meta.url)),
    'extension.tsx'
)
const env = { command: 'serve', mode: 'test' }
assert.throws(function duplicatePublicEntry() {
    createFrontendConfig(env, { entries: { 'bundle.js': extension } })
}, /conflicts/)
assert.throws(function invalidEntryPath() {
    createFrontendConfig(env, { entries: { '../panel.tsx': extension } })
}, /relative/)

const server = await createServer(
    mergeConfig(
        createFrontendConfig(env, {
            entries: { 'extensions/panel.tsx': extension },
        }),
        {
            configFile: false,
            cacheDir: resolve(process.env.TEST_TMPDIR, 'vite-cache'),
            optimizeDeps: { noDiscovery: true, include: [] },
            server: { host: '127.0.0.1', port: 0 },
        }
    )
)
try {
    await server.listen()
    const address = server.httpServer.address()
    const response = await globalThis.fetch(
        `http://127.0.0.1:${address.port}/extensions/panel.tsx`
    )
    assert.equal(
        response.status,
        200,
        'the stable entry name must work in development'
    )
    assert.match(await response.text(), /function Extension/)
    const stylesheet = await globalThis.fetch(
        `http://127.0.0.1:${address.port}/tailwind.css?direct`
    )
    assert.equal(
        stylesheet.status,
        200,
        'the shared stylesheet must work in development'
    )
    const font = (await stylesheet.text()).match(
        /url\(["']?(\/[^"')\s]+\.woff2)/
    )
    assert.ok(font, 'the shared stylesheet must reference its fonts')
    const fontResponse = await globalThis.fetch(
        `http://127.0.0.1:${address.port}${font[1]}`
    )
    assert.equal(
        fontResponse.status,
        200,
        'shared fonts must be served from the linked package'
    )
} finally {
    await server.close()
}
