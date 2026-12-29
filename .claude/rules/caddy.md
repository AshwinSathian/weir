---
paths:
  - "caddy/**"
---

# Caddy adapter

- The caddytest end-to-end tests listen on 127.0.0.1:9080 and :2999, so two runs at once on one machine fail.
- Caddy's admin endpoint refuses requests that carry browser fetch metadata. Check `:2019` by hand with a plain client such as curl.
- `caddy validate` against a Valkey store can spend the key-generation purge, and Caddy gives modules no way to detect validate (docs/runbook.md 7.8).
