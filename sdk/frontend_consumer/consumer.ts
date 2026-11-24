// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { TagsInput } from '@nvidia/remediation-orchestrator-frontend/components/TagsInput'
import { ChartLegend } from '@nvidia/remediation-orchestrator-frontend/components/charts/ChartLegend'
import ThemeSwitcher from '@nvidia/remediation-orchestrator-frontend/components/ThemeSwitcher'
import { formatBound } from '@nvidia/remediation-orchestrator-frontend/charts/chart-utils'
import type { LegendDataset } from '@nvidia/remediation-orchestrator-frontend/charts/chart-types'
import '@nvidia/remediation-orchestrator-frontend/styles.css'

export { ChartLegend, TagsInput, ThemeSwitcher, formatBound }
export const datasets: LegendDataset[] = []
