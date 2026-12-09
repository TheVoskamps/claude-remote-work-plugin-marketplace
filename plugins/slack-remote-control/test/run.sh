#!/usr/bin/env bash
# Runs the plugin's tests with Node's built-in test runner, from any working directory.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec node --test 'test/*.test.mjs'
