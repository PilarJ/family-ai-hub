# Company invoice summary

The first company function is read only: the number and sum of issued invoices per currency as of a given day
(tool `work_invoice_summary`, REST `/v1/work-invoices/summary`). There are no writes or payments.

**The real connection to an accounting system is still open.** What is delivered is the adapter contract and
a reference implementation over test data. Reference results always have `demo: true`, even in a production
installation: the source flag is stored with the task and with its result, and REST, MCP (also in the text
response) and the web administration show it. A worker can only mark a task as simulated; it cannot remove the
demo mark of an installation.

## Separation from the family

The company runs as a separate Compose profile `work`: its own PostgreSQL, its own identities and tokens, its
own secret key and adapter key, and separate networks. Neither a family account nor a family token exists in
this installation.

## Company worker and queue

The `work` profile has its own queue worker, the `work-worker` service. It takes tasks from the queue of the
company database with the same `/v1/work/*` protocol as family nodes, but from the company interface. It has
no access to the database, the family networks or secrets, and it connects outwards nowhere except `work-api`
and `work-adapter`.

It can do a single kind of task, the **invoice summary as of a date** (`work.invoice_summary`), and it only
reads. The result contains the date, the number and the sum per currency.

| Where | How |
|---|---|
| REST on the company interface | `POST /v1/tasks` with `{"type":"work.invoice_summary","space":"work","instruction":"2026-12-31","idempotency_key":"…"}`, then `GET /v1/tasks/{id}` and `GET /v1/tasks`. `detail_path` in the response is just `/v1/tasks/{id}` (the company interface has no task web pages), opened with the same token |
| MCP on the company interface | `task_create`, `task_get`, `task_list` |

Only an adult or a service account with the `work_reader` role in the `work` space, which still has the tool
`work_invoice_summary` allowed, may create and read the task. Whoever loses the right also loses the results,
and their waiting tasks are cancelled before being picked up. The family interface neither offers nor accepts
this task type, and the company one accepts no family type. The immediate query `work_invoice_summary` keeps
working the same way even when the worker is not running; at that time a task waits in the state `queued`.
When the adapter is unavailable, the Hub tries at most three times and the task then ends with an error.

### Diagnostics

`./hub status` lists the company nodes, and `./hub doctor` distinguishes for `work-worker`: not registered,
revoked, not receiving tasks (with the reason), not heard from for more than 90 s, available. A running
container alone does not prove that the worker really takes from the queue; the line `company node work-worker` decides.

### Worker token

The token `work_node_token` is created at the first start of the company part in the `work-node` volume (the
one-off `work-token` service), and `work-migrate` registers the `work-worker` node with it. `./hub start`,
updates and restoring an older backup therefore need no further step. The token is not in the backup; after a
restore the registration is adjusted to the current one.

If the token leaks: `./hub work admin node revoke --name work-worker` (a restart does not renew it), then
`./hub work disable` and `./hub work enable`, which creates a new one.

## Adapter contract

Machine-readable in `config/work/adapter-contract.json` (OpenAPI 3.1).

```
GET /invoices/summary?as_of=2026-12-31
Authorization: Bearer <key>
```

```json
{
  "as_of": "2026-12-31",
  "currencies": [
    {"currency": "CZK", "count": 5, "total": "21570.80"},
    {"currency": "EUR", "count": 3, "total": "1600.05"}
  ],
  "source": "test data (reference adapter)",
  "demo": true
}
```

(`source` reads "test data (reference adapter)".)

- `total` is always a string with two decimal places, never a JSON number. Internally it is computed in whole
  hellers and cents. Currencies with a different number of places are not supported.
- Invoices issued up to and including `as_of` are counted, without drafts and cancelled ones. Credit notes
  with a negative total reduce the sum. Both paid and unpaid ones are counted.
- Currencies are sorted and do not repeat. When nothing matches, `currencies` is an empty array.

The client in the Hub (`work.HTTPClient`) validates the response strictly: an unknown field, a number instead
of a string, a different date, a redirect, a different content type or a response that is too large mean the
error `unavailable`. Neither the address nor the response content gets into the error.

## Reference adapter

```bash
HUB_ADAPTER_KEY="$(openssl rand -base64 24)" HUB_LISTEN=127.0.0.1:8095 hubd work-adapter
```

| Variable | Meaning |
|---|---|
| `HUB_ADAPTER_KEY` (`_FILE`) | required key, at least 16 characters |
| `HUB_LISTEN` | default `127.0.0.1:8095` |
| `HUB_WORK_INVOICES_FILE` | your own test data; without it the built-in copy of `config/work/invoices.json` |

The checksums for the test data are kept separately in `config/work/expected.json`, and a test compares them
over HTTP.

## What to decide for a real connection

1. Which accounting system, and what interface and read-only sign-in it has.
2. Which documents belong in the summary (advance invoices, credit notes, states) and which date is decisive
   (issue, taxable supply).
3. Whether the summary covers all companies, or one.

Then an adapter is written with the same contract, `demo: false`, with its own read-only key, and the company
API's `HUB_ADAPTER_URL` is pointed at it. It is verified by comparing with totals taken directly from the
accounting for several days.
