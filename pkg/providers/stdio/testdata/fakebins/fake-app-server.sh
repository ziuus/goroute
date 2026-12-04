#!/bin/sh
# Fake app-server used by the stdio transport tests. It reads exactly one
# JSON-RPC line, records it (and its pid) for the test, then answers in the
# mode selected by FAKE_MODE: happy (streamed deltas + done) or error frame.
if [ -n "$FAKE_PIDFILE" ]; then printf '%s\n' "$$" > "$FAKE_PIDFILE"; fi
read -r line
if [ -n "$FAKE_LOG" ]; then printf '%s\n' "$line" >> "$FAKE_LOG"; fi
case "$FAKE_MODE" in
  error)
    printf '%s\n' '{"jsonrpc":"2.0","id":1,"error":{"code":42,"message":"boom"}}'
    ;;
  *)
    printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"delta":"hel"}}'
    printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"delta":"lo"}}'
    printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"done":true}}'
    ;;
esac
