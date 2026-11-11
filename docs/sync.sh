#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Runs docsync with the generated documentation. The first argument is the
# docsync binary; the rest are its flags, with runfile paths.

set -euo pipefail

docsync="$1"
shift
exec "$docsync" "$@"
