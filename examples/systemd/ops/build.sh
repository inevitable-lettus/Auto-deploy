#!/bin/sh
# Build the release in its own folder. Nothing here may touch the live version.
set -eu
npm ci
npm run build
