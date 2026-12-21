#!/bin/sh
# Run from the repository root on macOS. Tests create isolated short-path homes.
set -eu
browser=${MOTE_TEST_BROWSER:-$(command -v agent-browser)}
chrome=${CHROME_BIN:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
test -x "$chrome"
AGENT_BROWSER_EXECUTABLE_PATH="$chrome" MOTE_TEST_BROWSER="$browser" \
  go test -count=1 -v -run TestChrome ./internal/tools/browser
