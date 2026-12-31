# llm-proxy

Lightweight LLM API proxy that converts between OpenAI, Claude, and Gemini API formats.

[English](README.md) | [中文](docs/README.zh-CN.md)

## Features

- **Multi-format conversion**: OpenAI ↔ Claude Messages API ↔ Google Gemini ↔ OpenAI Responses API
- **Model aliases**: Map any model name to an upstream model (e.g. `claude-sonnet-4-6` → `Qwen3-32B`)
- **API key management**: Per-key model authorization with allowed/denied lists
- **Model-based routing**: Route different models to different upstream channels
- **Streaming support**: SSE streaming with real-time format conversion
- **Thinking tags**: Automatic `<think>`/`</think>` tag handling for reasoning models
- **Multi-channel**: Multiple upstream channels with pass-through or proxy mode
- **HTTP proxy**: Optional SOCKS5 proxy support
- **Token statistics**: Per-key input/output token usage with interval or request-count triggers
- **Token counting**: Precise pre-count via tiktoken, fallback when upstream usage is missing
- **Automatic retry/failover**: Try other channels on upstream failure (configurable status codes)
- **Parameter override**: Modify request fields before forwarding (set/delete/prepend/append)
- **Channel health check**: Background health probing with `GET /health/channels` endpoint
- **Circuit breaker**: Per-channel circuit breaker to avoid cascading failures
- **Passthrough control**: Per-channel passthrough mode (`auto`, `always`, `never`)
- **Thinking suffix**: Automatic `-thinking` / `-nothinking` model suffix handling
- **Gemini CLI support**: Full Gemini API support (`/v1beta/models/{model}:generateContent`)
- **Structured logging**: Level-based logging (DEBUG/INFO/WARN/ERROR) with request ID tracking
- **First token latency**: Track first token time for streaming requests
- **Audit logging**: Optional JSONL audit log for every request
- **Usage reports**: HTTP endpoint for usage report generation (text/JSON)
- **Log rotation**: File-based log rotation with configurable size and retention

## Quick Start

```bash
go build -o llm-proxy && ./llm-proxy --config config.yaml
```

## Configuration

```yaml
server:
  port: 8080
  timeout: "30s"     # upstream request timeout, 0 or empty for no timeout
  verify_ssl: true   # set to false to skip upstream TLS certificate verification
  tls:
    cert: /path/to/cert.pem
    key: /path/to/key.pem

channels:
  - name: "primary"
    api_key: "sk-xxx"
    base_url: "https://api.upstream.com"
    format: "openai"
    models:
      - "model-a"
      - "model-b"

default_channel: "primary"

model_aliases:
  "claude-sonnet-4-6": "model-a"
  "gpt-4o": "model-b"

api_keys:
  - key: "sk-user-1"
    name: "user-1"
    allowed:
      - "claude-sonnet-4-6"
    denied: []
    channels:
      "claude-*": ["primary"]

proxy:
  enabled: true
  type: "socks5"
  addr: "127.0.0.1:1080"

stats:
  enabled: true
  interval: "5m"
  request_count: 100

# Automatic retry/failover
retry:
  enabled: true
  max_attempts: 3
  status_codes: [429, 500, 502, 503, 504]

# Parameter override — modify request fields before forwarding
param_override:
  - path: "temperature"
    mode: "set"
    value: 0.7

# Channel health check
health_check:
  enabled: true
  interval: "30s"
  timeout: "5s"
  unhealthy_threshold: 3
  healthy_threshold: 1

# Circuit breaker
circuit_breaker:
  enabled: true
  fail_threshold: 5
  timeout: "30s"
  half_open_max: 1

# Structured logging
log:
  level: "info"           # "debug", "info", "warn", "error"
  file: "logs/llm-proxy.log"  # "" = stdout only
  max_size: "100MB"       # max file size before rotation
  max_files: 3            # number of rotated files to keep
  audit_file: "logs/audit.jsonl"  # JSONL consumption audit, "" = disabled
  format: "text"          # "text" or "json"
```

### Configuration Reference

| Field | Description |
|-------|-------------|
| `server.port` | Listen port, default 8080 |
| `server.timeout` | Upstream request timeout (e.g. `"30s"`), 0 or empty = no timeout |
| `server.verify_ssl` | Verify upstream TLS certificate, default `true`, set `false` to skip |
| `server.admin_key` | Optional key protecting `/usage` and `/health/channels` (via `Authorization: Bearer` or `X-API-Key`) |
| `channels` | Upstream channel list (name, API key, base URL, format, models) |
| `channels[].passthrough` | Passthrough mode: `"auto"` (default), `"always"`, `"never"` |
| `default_channel` | Fallback channel when no API key matches |
| `model_aliases` | Model alias mapping, client uses alias, proxy translates to upstream model |
| `api_keys[].key` | Client API key |
| `api_keys[].name` | Human-readable name for logging |
| `api_keys[].allowed` | Allowed models (empty = all allowed) |
| `api_keys[].denied` | Denied models |
| `api_keys[].channels` | Model-to-channel routing with `*` wildcard support |
| `proxy.enabled` | Enable SOCKS5 proxy |
| `stats.enabled` | Enable token usage statistics |
| `stats.interval` | Periodic stats output (e.g. `"5m"`, `"1h"`) |
| `stats.request_count` | Stats output after N requests (0 = disabled) |
| `retry.enabled` | Enable automatic retry on upstream failure |
| `retry.max_attempts` | Maximum retry attempts across channels |
| `retry.status_codes` | HTTP status codes that trigger retry |
| `param_override[].path` | Request field to modify (e.g. `"model"`, `"temperature"`) |
| `param_override[].mode` | `set`, `delete`, `prepend`, or `append` |
| `param_override[].value` | Value for `set`/`prepend`/`append` |
| `health_check.enabled` | Enable background channel health probing |
| `health_check.interval` | Check interval (e.g. `"30s"`) |
| `health_check.timeout` | Request timeout per check (e.g. `"5s"`) |
| `health_check.unhealthy_threshold` | Consecutive failures to mark unhealthy |
| `health_check.healthy_threshold` | Consecutive successes to mark healthy |
| `circuit_breaker.enabled` | Enable circuit breaker |
| `circuit_breaker.fail_threshold` | Consecutive failures to trip (default 5) |
| `circuit_breaker.timeout` | How long to stay open (e.g. `"30s"`) |
| `circuit_breaker.half_open_max` | Requests allowed in half-open state (default 1) |
| `log.level` | Log level: `"debug"`, `"info"`, `"warn"`, `"error"` |
| `log.file` | Log file path, empty = stdout only |
| `log.max_size` | Max file size before rotation (e.g. `"100MB"`) |
| `log.max_files` | Number of rotated files to keep |
| `log.audit_file` | JSONL consumption audit file (empty = disabled) |
| `log.format` | Log format: `"text"` or `"json"` |

## API

### Chat Completions

```bash
curl -X POST http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer sk-user-1" \
  -d '{
    "model": "claude-sonnet-4-6",
    "messages": [{"role": "user", "content": "Hello"}],
    "stream": true
  }'
```

### List Models

```bash
# All models
curl http://localhost:8080/v1/models

# Filtered by API key
curl -H "Authorization: Bearer sk-user-1" http://localhost:8080/v1/models

# Single model info
curl http://localhost:8080/v1/models/claude-sonnet-4-6
# Returns: {"id":"claude-sonnet-4-6","object":"model","owned_by":"llm-proxy","alias_for":"model-a"}
```

### Route Selection

The proxy selects an upstream channel in this order:

1. `X-Channel` header — explicit channel name
2. `X-Target-Format` header — channel format
3. `Authorization` / `X-API-Key` — API key routing
4. `default_channel` — fallback

### Supported API Key Headers

| Header | Description |
|--------|-------------|
| `Authorization: Bearer <key>` | Standard OpenAI format |
| `X-API-Key: <key>` | Generic format |
| `x-goog-api-key: <key>` | Gemini format |

## Format Support

| Client Format | Upstream Format | Direction |
|---|---|---|
| Claude Messages | OpenAI | Claude → OpenAI |
| Gemini | OpenAI | Gemini → OpenAI |
| OpenAI | Gemini | OpenAI → Gemini |
| Responses API | Chat Completions | Responses → Chat |
| Chat Completions | Responses API | Chat → Responses |
| OpenAI | OpenAI | Passthrough |

### Responses API Support

- `POST /v1/responses` — OpenAI Responses API endpoint
- Automatic conversion: Responses API requests are converted to Chat Completions for upstream, responses converted back
- Streaming: Responses SSE events (`response.output_text.delta`, `response.function_call_arguments.delta`, etc.) are converted to Chat Completions SSE chunks
- Tool calls: `function_call` items converted between formats
- Reasoning: `response.reasoning_summary_text.delta` → `reasoning_content` delta

### Claude Format Support

- `text` / `image` / `tool_use` / `tool_result` content types
- System prompt (string and array)
- Streaming events: `message_start`, `content_block_start`, `content_block_delta`, `content_block_stop`, `message_delta`, `message_stop`
- Thinking tags (`thinking`) auto-detected and converted

### Gemini Format Support

- `contents` / `systemInstruction` message format
- `functionCall` / `functionResponse` tool calls
- `thought` thinking content
- Streaming response converted to Gemini format

## Token Statistics

Per-API-key token usage is tracked and logged. Two trigger modes can be configured independently:

```yaml
stats:
  enabled: true
  interval: "5m"        # Print stats every 5 minutes
  request_count: 100    # Print stats after every 100 requests
```

Example output:

```
[stats] === interval:5m0s ===
[stats]   api_key:claude-user          | requests=     5 | input_tokens=        55 | output_tokens=       250
[stats]   api_key:openai-user          | requests=     2 | input_tokens=        22 | output_tokens=       100
[stats]   (total)                 | requests=     7 | input_tokens=        77 | output_tokens=       350
```

Requests without an API key are counted under `(anonymous)`.

## Token Counting

Input tokens are counted locally using tiktoken before sending to upstream.
This ensures accurate token statistics even when the upstream doesn't return usage data,
and enables quota checks before the request is sent.

## Retry / Failover

When an upstream channel returns a retriable status code (429/500/502/503/504 by default),
the proxy automatically retries the request on the next healthy channel:

```yaml
retry:
  enabled: true
  max_attempts: 3          # Try up to 3 channels
  status_codes: [429, 500, 502, 503, 504]
```

Channels are tried in health order: healthy > unknown > unhealthy.

## Parameter Override

Modify request fields before forwarding to upstream. Supports four modes:

| Mode | Description |
|------|-------------|
| `set` | Replace the field value entirely |
| `delete` | Remove the field |
| `prepend` | Prepend value to existing string |
| `append` | Append value to existing string |

```yaml
param_override:
  - path: "temperature"
    mode: "set"
    value: 0.7
  - path: "max_tokens"
    mode: "delete"
  - path: "model"
    mode: "set"
    value: "claude-sonnet-4-6"
```

## Channel Health Check

Background goroutine pings each channel periodically to determine health status.
Unhealthy channels are deprioritized in the retry pool.

```yaml
health_check:
  enabled: true
  interval: "30s"
  timeout: "5s"
  unhealthy_threshold: 3
  healthy_threshold: 1
```

### Health Status API

```bash
curl http://localhost:8080/health/channels
```

Returns:

```json
{
  "channels": [
    {
      "name": "primary",
      "status": "healthy",
      "consecutive_ok": 5,
      "consecutive_fail": 0,
      "response_time_ms": 120,
      "last_check": "2026-04-28T10:00:00Z"
    }
  ]
}
```

Possible statuses: `healthy`, `unhealthy`, `unknown`.

## Circuit Breaker

Per-channel circuit breaker to avoid cascading failures when an upstream is down.

```yaml
circuit_breaker:
  enabled: true
  fail_threshold: 5     # open after 5 consecutive failures
  timeout: "30s"        # stay open for 30s, then try half-open
  half_open_max: 1      # allow 1 request in half-open state
```

States: `closed` (normal) → `open` (rejecting) → `half-open` (testing) → `closed` (recovered).

## Logging

### Structured Logging

```yaml
log:
  level: "info"                # "debug", "info", "warn", "error"
  file: "logs/llm-proxy.log"  # log file, empty = stdout only
  max_size: "100MB"           # max file size before rotation
  max_files: 3                # number of rotated files to keep
  format: "text"              # "text" or "json"
```

When `LLM_PROXY_DEBUG` env var is set, debug logging is enabled regardless of config level.

### Audit Logging

Every request is optionally logged to a JSONL audit file for consumption tracking:

```yaml
log:
  audit_file: "logs/audit.jsonl"  # empty = disabled
```

Each line is a JSON object with fields: `request_id`, `api_key`, `channel`, `model`, `in_tokens`, `out_tokens`, `duration_ms`, `first_token_ms`, `is_stream`, `status_code`, `error`.

### Usage Reports

Generate usage reports from audit logs:

```bash
# Full report (text)
curl http://localhost:8080/usage

# JSON report
curl http://localhost:8080/usage?format=json

# Per API key report
curl http://localhost:8080/usage/claude-user

# Per API key JSON report
curl http://localhost:8080/usage/claude-user?format=json
```

Example text output:

```
=== Usage Report (generated at 2026-05-20 01:20:00) ===
Total Requests: 100
Total Tokens: In=5000 Out=15000
Errors: 2
Avg Duration: 1200ms

=== By API Key ===
API Key             |   Reqs | In Tokens  | Out Tokens | Errors
--------------------+--------+------------+------------+-------
claude-user         |     60 |       3000 |       9000 |     1
openai-user         |     40 |       2000 |       6000 |     1

=== By Model ===
Model                   |   Reqs | In Tokens  | Out Tokens | Errors
-------------------------+--------+------------+------------+-------
gpt-4o                   |     50 |       2500 |       7500 |     1
claude-sonnet-4-6        |     30 |       1500 |       4500 |     0
gpt-3.5-turbo            |     20 |       1000 |       3000 |     1

=== By Channel ===
Channel         |   Reqs | In Tokens  | Out Tokens | Errors
-----------------+--------+------------+------------+-------
minimax          |     70 |       3500 |      10500 |     1
backup           |     30 |       1500 |       4500 |     1

=== By Hour ===
Hour             |   Reqs | In Tokens  | Out Tokens
-----------------+--------+------------+------------
2026-05-20 00:00 |     30 |       1500 |       4500
2026-05-20 01:00 |     70 |       3500 |      10500
```

### Log Format

Request logs include a unique request ID and first token latency:

```
[INFO] relay request | request_id=62600bcfb0c38254de9c03e9db2c575f | channel=minimax | model=claude-sonnet-4-6->Qwen3-32B | status=200 | in_tokens=13 | out_tokens=135 | duration=1.002s | api_key=claude-user
```

Error logs include structured error codes:

```
[ERROR] upstream error | request_id=... | status=503 | code=RELAY-001 | error=connection refused
```

### Error Codes

| Code | Module | Description |
|------|--------|-------------|
| `RELAY-001` | Relay | Upstream error |
| `RELAY-002` | Relay | Retry exhausted |
| `RELAY-003` | Relay | Stream error |
| `CB-001` | Circuit Breaker | Circuit breaker open |
| `HEALTH-001` | Health Check | Channel unhealthy |

## Build

```bash
# Static binary
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -buildid=" -o llm-proxy
```

## Use Cases

### Scenario 1: Access OpenAI upstream via Claude/Gemini CLI

```bash
export ANTHROPIC_BASE_URL=http://your-proxy:8080/v1
export ANTHROPIC_AUTH_TOKEN=sk-claude-user-1
claude -p "hello" --model claude-sonnet-4-6
```

### Scenario 2: Multi-user model authorization

```yaml
api_keys:
  - key: "sk-team-dev"
    name: "dev-team"
    allowed:
      - "claude-sonnet-4-6"
      - "gpt-4o"

  - key: "sk-team-test"
    name: "test-team"
    allowed:
      - "gpt-3.5-turbo"
    denied:
      - "claude-opus-4-7"
```

### Scenario 3: Model-based channel routing

Route different models to different upstream channels:

```yaml
api_keys:
  - key: "sk-user-1"
    channels:
      "claude-*": ["claude-channel"]
      "gpt-*": ["openai-channel"]
```
