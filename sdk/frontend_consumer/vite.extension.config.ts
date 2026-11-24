// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { defineConfig, mergeConfig } from 'vite'
import { resolve } from 'node:path'
import { createFrontendConfig } from '@nvidia/remediation-orchestrator-frontend/vite'

export default defineConfig((env) => {
    return mergeConfig(
        createFrontendConfig(env, {
            entries: {
                'extensions/panel.tsx': resolve(__dirname, 'extension.tsx'),
            },
            tailwindSources: [resolve(__dirname, 'extension-template.html')],
        }),
        { build: { outDir: resolve(__dirname, 'extension-dist') } }
    )
})
