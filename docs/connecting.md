# Connecting in the browser: Claude, Home Assistant, Rohlík, Alza

You do everything as the owner, on the computer running the Hub, in **Settings**.
Enter passwords and tokens only into the Hub.

## Before you start

1. Once, in the terminal: `./hub update-agent enable --prod`.
2. **Settings > Parts of the Hub**: tick **Home Assistant** and **Servers for AI (MCP)**, save. The servers come up in about a minute.

## Claude (web and phone)

You need a Cloudflare account with your own domain in it.

1. Cloudflare: **Networking > Tunnels > Create a tunnel**. From the offered command copy only the token (it
   starts with `eyJ`), do not run the command.
2. On the tunnel, **Routes > Add route > Published application**: a subdomain (for example `hub`), your
   domain, Service URL exactly `http://hub:8081`. Do not switch on Cloudflare Access.
3. Hub: **Settings > Remote access**. Paste the public address
   (`https://hub.your-domain.com`), the token and your password, confirm. Wait for the state **connected**.
4. At <https://claude.ai/customize/connectors> choose **Add > Add custom connector** and paste
   `https://hub.your-domain.com/mcp`.
5. **Connect**, sign in to the Hub and choose **Allow**. The connector then works on the phone too.

Test: tell Claude "save to the Hub that the test works" and find the note in the Hub under **Memory**.

Every family member connects with their own Hub account and sees only what they are entitled to.
Disconnecting: **Connections**. Switching the whole access off:
**Settings > Remote access > Turn off**.

## Home Assistant

1. In Home Assistant create a user without administrator rights for the Hub, sign in as that user and create
   a long-lived access token in the profile, on the **Security** tab.
2. Hub: **Settings > Home Assistant > Connections**. Paste the address (e.g.
   `http://192.168.1.10:8123`) and the token, choose **Test the connection** and then
   **Save**.
3. **What it may read**: tick the entities and save each page separately.

The Hub only reads values, it controls nothing. Other members need access to the **Household**
space (**Administration**). From outside it shows the last loaded value and refreshes it after 30
seconds.

## Rohlík

1. **Settings > Servers for AI > Rohlík**. The details are pre-filled, enter the password and
   **Add server**.
2. **Connect an account** and sign in on the Rohlík page. Do this on the computer running the
   Hub; it redirects back to its local address.
3. On the server's page, **Test the connection and load tools**.
4. **Decide about new tools all at once**: search and reading as
   *read only*, the cart as *changes data (no confirmation)*, everything that orders, cancels an order
   or pays as *order or payment*. Tick who may use them and save.
5. Start a new conversation in Claude. If it does not see the tools, disconnect and reconnect the connector.

A tool classified as an order never runs by itself: it is confirmed within 15 minutes under
**Connections > Order confirmations**, and only at home. If the Hub runs on the address
`127.0.0.1`, only on the computer running the Hub.

## Alza (or another MCP server of your own)

1. **Settings > Servers for AI > Add your own address**.
2. Name `Alza`, short name `alza`, the address of your MCP server (usually ending with `/mcp`).
3. Sign-in: **sign in on the server (OAuth)** if you sign in to it in the
   browser; **token** if you have a key. Whose account: **each member their own**, or a
   shared one.
4. Then continue as for Rohlík from step 2.

The Hub has no server for Alza of its own; it connects the one you already run.

## When something does not work

| Problem | What to do |
|---|---|
| Remote access does not connect | check the token and the Service URL `http://hub:8081` |
| The state is connected, but Claude does not connect | look for blocked requests in Cloudflare **Security > Events**; switch off Access |
| Claude does not see the tools | server switched on, tool approved and allowed to that member, new conversation |
| Anything else | `./hub doctor --prod` |
