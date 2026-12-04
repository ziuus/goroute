#!/bin/sh
# Fake Devin ACP app-server: answers each JSON-RPC turn as it arrives, recording
# the initialize, session/new and session/prompt lines the adapter sends.
if [ -n "$FAKE_PIDFILE" ]; then printf '%s\n' "$$" > "$FAKE_PIDFILE"; fi
read -r l1
if [ -n "$FAKE_LOG" ]; then printf '%s\n' "$l1" >> "$FAKE_LOG"; fi
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
read -r l2
if [ -n "$FAKE_LOG" ]; then printf '%s\n' "$l2" >> "$FAKE_LOG"; fi
if [ "$FAKE_MODE" = "error" ]; then
  printf '%s\n' '{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"no session"}}'
  exit 0
fi
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sess-1"}}'
read -r l3
if [ -n "$FAKE_LOG" ]; then printf '%s\n' "$l3" >> "$FAKE_LOG"; fi
printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"AC"}}}}'
printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"P"}}}}'
printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}'
