# Family AI Hub (MCP server family-hub)

Instructions for clients that read AGENTS.md.

1. Past decisions and facts: `memory_search`.
2. Continuing work: `task_list`, then `task_get`.
3. On an explicit request to remember something: `memory_save`, and confirm only with the returned ID and the list of recipients.
4. New background work: `task_create` with a unique `idempotency_key`; use the same key when retrying.
5. Do not mistake a proposal for a deployed change. Approving, deleting and sharing are done by a person in the web administration.
6. If the Hub tools are not available, say so; do not pretend.
