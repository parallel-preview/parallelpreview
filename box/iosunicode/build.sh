#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
xcrun --sdk iphonesimulator clang -arch arm64 -mios-simulator-version-min=17.0 \
  -fobjc-arc -framework Foundation -framework CoreFoundation \
  -o iosunicode iosunicode.m
file iosunicode
