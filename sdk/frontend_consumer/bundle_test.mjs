// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { resolve } from 'node:path'
import process from 'node:process'

const directory = resolve(process.argv[2])
const manifest = JSON.parse(
    await readFile(resolve(directory, '.vite/manifest.json'), 'utf8')
)
const entry = manifest['consumer.ts']
assert.ok(entry?.isEntry, 'the consumer must be a built entry point')
const javascript = await readFile(resolve(directory, entry.file), 'utf8')
assert.match(javascript, /TagsInput/)
assert.match(javascript, /ChartLegend/)
assert.ok(entry.css?.length, 'component styles must be extracted')
const styles = await Promise.all(
    entry.css.map(function readStyles(path) {
        return readFile(resolve(directory, path), 'utf8')
    })
)
assert.match(styles.join('\n'), /chart-legend/)
assert.match(styles.join('\n'), /\.cm-editor/)
