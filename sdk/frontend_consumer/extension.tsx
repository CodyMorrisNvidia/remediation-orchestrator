// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { ChartLegend } from '@nvidia/remediation-orchestrator-frontend/components/charts/ChartLegend'
import { useState } from 'react'

export function Extension() {
    const [hidden, setHidden] = useState(new Set<number>())
    return <ChartLegend datasets={[]} hidden={hidden} onChange={setHidden} />
}
