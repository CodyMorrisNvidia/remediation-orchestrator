// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { defineConfig, type PluginOption } from 'vite'
import tailwindcss from '@tailwindcss/vite'
import { resolve } from 'node:path'

export default defineConfig({
    root: __dirname,
    plugins: [tailwindcss() as PluginOption],
    resolve: {
        dedupe: ['react', 'react-dom', 'chart.js'],
    },
    build: {
        manifest: true,
        rollupOptions: {
            input: resolve(__dirname, 'consumer.ts'),
            preserveEntrySignatures: 'strict',
        },
    },
})
