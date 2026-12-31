# Error codes

REST returns `{"error":{"code","message","correlation_id"}}`. An MCP tool returns `isError: true`, the text `Error (code): message` (in a Czech installation the word `Error` and the message are Czech) and the structured form `{"code","message","correlation_id"}`. The message is in the language of the installation (English or Czech, see [Language](../docs/operations.md#language)) and contains no secrets and no record text. You can look up the `correlation_id` in the log.

| Code | HTTP | Meaning | What to do |
|---|---|---|---|
| `unauthorized` | 401 | The token is missing, expired or revoked. `/mcp` sends `WWW-Authenticate` with the metadata address. | Sign in again or issue a token. |
| `forbidden` | 403 | The profile does not allow the tool, or only a person in the web administration may do the operation (deleting, allowing voice access, approving). | Do not retry. |
| `forbidden` | 421 | The request arrived with a foreign `Host` header. | Use the configured address of the Hub. |
| `not_found` | 404 | The record does not exist, or you have no access to it. Both look the same on purpose. | Check the ID. |
| `invalid_request` | 400 | Invalid body, unknown field or parameter (for example `user_id`), value out of range. | Fix the request. |
| `invalid_request` | 405, 415 | Method not allowed, wrong `Content-Type`. | Fix the request. |
| `too_large` | 413 | Text, attachment or body over the limit. | Make it smaller. |
| `version_conflict` | 409 | Someone changed the record in the meantime. | Load the current version and repeat. |
| `idempotency_conflict` | 409 | The same `idempotency_key` with different content. | Use a new key. |
| `state_conflict` | 409 | The operation is not possible in the task's current state. | Load the task state. |
| `lease_lost` | 409 | The work node no longer holds the lease. Nothing changed. | Drop the task. |
| `rate_limited` | 429 | Too many attempts. | Wait as `Retry-After` says. |
| `unavailable` | 503 | Overload, timeout or an unavailable dependency. | Retry later; for a write, first check whether it already happened. |
| `internal` | 500 | Unexpected error. | Report it with the `correlation_id`. |
