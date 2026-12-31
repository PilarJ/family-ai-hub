# Remote access through Cloudflare Tunnel

Remote access is optional. The Hub works locally without it. Once turned on, the public listener is reachable
(`/mcp`, `/oauth/*`, OAuth metadata and the sign-in page style); administration, approvals, the API for worker nodes,
Home Assistant and the database stay on the local network only. You need no public IP, DDNS or port forwarding at home:
`cloudflared` opens the connection outwards (port 7844).

The procedure with a live account and domain was not tried during development (test A17 has not been carried out).
Item names in the Cloudflare dashboard may differ; the source is the documentation at
<https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/>.

## What you need

- a production installation (`./hub install --prod`); the demo is not exposed to the internet,
- an owner with sign-in set up (a used invitation),
- a domain managed in Cloudflare. For a single-level subdomain (`ai.example.cz`) the ordinary certificate is enough; a
  multi-level one (`hub.doma.example.cz`) requires an Advanced Certificate.

## 1. Create a named, remotely managed tunnel

1. In the Cloudflare dashboard open **Networking > Tunnels > Create a tunnel**, choose
   `cloudflared`, enter a name (for example `family-hub`) and create it.
2. From the offered installation command copy **only the token** (a long string starting with `eyJ`).
   Do not run the command; the Hub runs the connector. Do not save or send the token anywhere.
3. On the tunnel choose **Routes > Add route > Published application**: subdomain and domain (for example
   `ai.example.cz`), Service URL **`http://hub:8081`**. The name `hub` is valid inside the Compose network.

Without a Cloudflare Access application the address is public. Do not turn on Access in front of MCP: the Claude and
ChatGPT clients cannot pass another interactive sign-in. The Hub enforces permissions itself.

## 2. Turn it on

**In the browser:** `<Hub address>/settings` > **Remote access**. You fill in the public address and
token, the owner's password again, and confirm that the Hub's sign-in will be reachable from the internet. The page shows
the connection state and the address for clients, and can replace the token or turn access off.

**In a terminal**, the same:

```bash
./hub tunnel enable --prod
```

The command checks that the local Hub is ready and the owner can sign in, asks for the public address and requires
confirmation with the words `turn on`. Then it starts only the public listener (without the tunnel, unreachable
from outside) and checks from inside that the OAuth metadata point exactly to the given address, `/mcp` without sign-in
answers 401 with a challenge, and `/admin`, `/metrics`, `/v1/work/*` and `/approve/*` return 404. Only then does it read
the token with hidden input and hand it to `cloudflared`. When any step fails (the tunnel connection too), the previous
setting is restored; the same applies to `rotate-token`. The token is saved only to
`$HUB_HOME/prod/settings/tunnel/tunnel_token` (mode 0600). Of the services, `cloudflared` reads it (and `api`, which
writes it there from the web, has access to it too); it appears neither on the command line nor in logs. Then check:

```bash
./hub doctor --prod
```

The diagnostics report four things separately: DNS resolution, the connection of `cloudflared` to Cloudflare, the public
listener, and the OAuth metadata through the public address (including that `/admin` returns 404). Do the real check from
another network (mobile data):

```bash
curl -i https://ai.example.cz/mcp -X POST          # expect 401 with WWW-Authenticate
curl -s https://ai.example.cz/.well-known/oauth-protected-resource/mcp
```

If your zone's WAF or Bot Fight Mode blocks requests, the client cannot connect; find the rejected requests under
**Security > Events** and adjust the rule for the Hub's hostname.

These commands verify only the signed-out part. Signed-in access from another network is demonstrated by the wizard
`./hub test --live --env prod`: before the tunnel outage and after it is restored, it shows a one-time value that you
save to memory through a connected client (below) from a phone on mobile data. The step passes only when the Hub received
it through an OAuth connection of that account on the public address and you confirm that the call did not come from the
computer the wizard runs on. Otherwise it stays `not_run`. So connect the clients beforehand (section 3).

## 3. Connect clients

Each adult connects with their own Hub account (invitation through `./hub invite`).

- **Claude** (web, after which it also works in the iOS app): Settings > Connectors > add a custom connector, address
  `https://ai.example.cz/mcp`. The Hub's sign-in and consent open.
- **ChatGPT**: adding your own MCP server on the web; availability depends on the plan, and it needs to be verified
  separately on an iPhone.
- **Other clients**: see [compatibility.md](compatibility.md), which also states what has been verified.

The hosts allowed for the redirect back from sign-in are changed by `HUB_OAUTH_REDIRECT_HOSTS` in the `env` file
(empty = built-in list), then `./hub start`.

Revoking one client or device (the others stay):

```bash
./hub admin --prod connection list
./hub admin --prod connection revoke --id <ID>
```

## Replacing the token

1. In Cloudflare, on the tunnel, choose **Rotate token** (Refresh token) and copy the new one.
2. `./hub tunnel rotate-token --prod` (input is hidden).

After rotation the old token opens no new connection, **but connections already established keep running**. If you
suspect a leak, also choose disconnecting existing replicas in Cloudflare („Also disconnect existing replicas“), or call
the API `DELETE /accounts/{account_id}/cfd_tunnel/{tunnel_id}/connections`. Then run `./hub tunnel enable` or
`./hub tunnel rotate-token` with the new token.

## Turning off and revoking

```bash
./hub tunnel disable --prod    # ends the connection, the public listener starts returning 404, deletes the token
```

Local access to memory, tasks and HA keeps working. Cloud clients lose the connection. To remove it for good, also delete
the route, DNS record and tunnel in Cloudflare and revoke the clients' connections in the Hub.

## Restart

`cloudflared` and the public listener run all the time and have `restart: unless-stopped`; they come back by themselves
after Docker restarts. Remote access turned off means they open no connections and the listener returns 404.
State: `./hub tunnel status --prod`.
