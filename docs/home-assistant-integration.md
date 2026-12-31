# The Family Hub dashboard in Home Assistant

The custom integration `family_hub` brings family tasks, shopping, events and due dates into Home Assistant as ordinary entities. It connects locally to the private interface of the Hub with a wall panel account. It is not the same thing as the [bridge and applier](home-assistant.md), which let the Hub read your home.

## What you need

- Home Assistant 2024.12 or newer.
- A route from Home Assistant to the Hub. A Hub that listens only on 127.0.0.1 (the default) gets one through [access from the home network](#access-from-the-home-network). A Hub that is already on the network accepts only the exact address from `HUB_BASE_URL`, preferably over HTTPS.
- A panel account. The integration does not accept a person's personal token.

## Preparation in the Hub (owner)

1. Open **All → Dashboard in Home Assistant**, at `/settings/panel`.
2. Create the panel account.
3. Tick what it may show. Without publishing, it sees nothing and the corresponding entity is unavailable. New tasks can be added only when the whole tasks module is published.
4. Shopping: create the first list in the Hub; the panel does not create it on its own.
5. Create a token (it is shown once). You can revoke it on the same page.

## Access from the home network

A Home Assistant on another device does not have to get the whole Hub. A small gate (the `panel-gate` service) adds a single port on the home network of this computer, **8474**, and forwards only what the integration uses: who am I, the overview for the dashboard, events, the recommended time for appliances, adding and completing a task, the shopping list and notification buttons. The web, sign-in, files, MCP and metrics do not go through it, and the Hub itself stays on 127.0.0.1. Only the panel account token can sign in.

1. On the dashboard page (`/settings/panel`), in the section **Access from the home network**, choose **Turn on** and confirm with your password. The update helper starts it; when the helper is not running, `./hub panel on` on the computer with the Hub does the same.
2. The page refreshes itself and shows the address `https://<computer-address>:8474` and the fingerprint of the gate's certificate.
3. When pairing, enter this address and the panel token, and compare the fingerprint with the page.
4. In your router, have the computer with the Hub always get the same address. After an address change, choose **Reconfigure** in Home Assistant.

Switch it off on the same page or with `./hub panel off`; that removes the port. On macOS the firewall may block the connection, see [operations](operations.md#panel-gate).

## Installation

The integration has its own repository, from which Home Assistant also offers new versions:

1. Open **Settings → Marketplace** (Home Assistant 2026.11 and newer), or **HACS** in an older version.
2. In the menu (three dots), choose **Custom repositories**, enter `https://github.com/PilarJ/family-ai-hub-ha` and the type **Integration**.
   Home Assistant asks you once to connect a GitHub account first (a free one is enough).
3. Find **Family AI Hub**, download it and restart Home Assistant.

Alternative without the repository: copy the folder `deploy/ha-integration/custom_components/family_hub` from the Hub package into `config/custom_components/family_hub` (Samba, Studio Code Server or SSH) and restart. An integration installed this way does not update itself.

What has been tried is listed in [Verified and not verified](#verified-and-not-verified).

## Pairing

1. **Settings → Devices & services → Add integration → Family AI Hub.**
2. Enter the Hub address and the panel token.
3. If the system does not trust the certificate on its own (the Hub's own authority), the integration shows the SHA-256 fingerprint. Compare it with the fingerprint on the dashboard page in the Hub and confirm only if they match (through the gate it always asks). The integration then remembers exactly this certificate; with any other it does not even send the token.
4. Unencrypted HTTP has to be allowed separately. The token then crosses the network in readable form.

After the certificate is renewed or the token revoked, Home Assistant asks you to sign in again. An address change is made with **Reconfigure** on the integration.

The **Configure** option offers the appliances for the recommended start (names from the Hub separated by commas).

## Entities

| entity_id | What it shows | Writing |
| --- | --- | --- |
| `todo.hub_rodina` | open published tasks | add (with a due date), complete |
| `todo.hub_nakupy` | open and recently bought items | add, tick off, put back |
| `calendar.hub_rodina` | events of the Hub calendar | no |
| `calendar.hub_terminy` | due dates of tasks, services and expiry dates | no |
| `sensor.hub_ukoly_dnes` | open tasks dated today | |
| `sensor.hub_po_terminu` | older days and today's times that have passed | |
| `sensor.hub_dalsi_termin` | the nearest upcoming task due date | |
| `sensor.hub_servis_do_30_dnu` | service jobs within 30 days | |
| `sensor.hub_platnosti_do_30_dnu` | expiry dates within 30 days | |
| `sensor.hub_posledni_sync` | last successful read, readable even during an outage | |
| `binary_sensor.hub_online` | whether the Hub responds | |

Depending on what is published, `sensor.hub_platby_do_30_dnu`, `sensor.hub_vzpominky_dnes` and `sensor.hub_doporuceny_start` may be added.

The numbers are never added together: a task due today whose time has passed is in both "today" and "overdue".

**entity_id mapping.** The integration suggests the names above. If they already exist in Home Assistant (a second panel, an earlier attempt), they get the suffix `_2`. Then either rename them in **Settings → Entities**, or adjust the names in the YAML of the dashboard and the automation.

Changes from the Hub show within 30 seconds (the integration reads every 15 s). During an outage the entities are unavailable, not zero.

## What the panel cannot do

- Reopen a completed task, change text or due date, delete.
- Tick off a task that each person completes separately.
- Show private, parental and sensitive records.
- Show photos from the album: the panel has no right to read files and we did not add it.

**A change the user did not see.** The list card in Home Assistant does not send the version of an item. The integration therefore compares the text and due date the card sent with the last known ones, and writes nothing if they differ. Home Assistant neither shows nor sends the note, assigned people, recurrence or a quantity outside the text, so a change to them cannot be detected this way: a click on a card opened earlier completes the task in its current form. The Hub checks the version from the integration's last read (at most 15 s old), not the one the user saw.

The event calendar `calendar.hub_rodina` always returns the whole requested period. When a single day does not fit into 500 occurrences (or reading would need too many requests), it reports an error instead of an incomplete result.

`calendar.hub_terminy` contains all open published tasks with a due date, including every prepared repetition (the Hub prepares them 62 days ahead), while the list for ticking off shows only the nearest of the repeating ones. Services and expiry dates are in it at most 90 days ahead. The Hub sends at most 1000 tasks; when there are more, a period that reaches into the cut-off part ends with an error. With an older Hub, the calendar has only the tasks from the list for ticking off.

Home Assistant reports a rejected change and the list returns to what the Hub says. A repeated submission of the same write is carried out only once.

## Buttons in notifications

The integration passes a press of a button whose action starts with `FAMILYHUB_` to the Hub on its own. All you need is the Home Assistant app on the phone and notifications set up in the Hub.

## Dashboard and automations

- `deploy/ha-integration/lovelace/tablet.yaml` and `phone.yaml`: **Settings → Dashboards → add dashboard → Edit → Raw configuration editor**, paste the whole file.
- `deploy/ha-integration/automations/phone-summary.yaml`: an example morning summary; adjust the name of the `notify` service.

## Voice (Assist)

Make the lists `todo.hub_nakupy` and `todo.hub_rodina` available to Assist in **Settings → Voice assistants → Expose**. The built-in list intents can then add and tick off an item (for example “add milk to the … list”, with the name of the list as Home Assistant shows it). Which sentences Home Assistant recognises depends on its language and version.

## Updates

Home Assistant offers a new version from the repository on its own; restart it after downloading. After a manual installation, replace the folder `custom_components/family_hub` with the new one after updating the Hub, and restart. Settings and entities stay.

## Removal

1. In Home Assistant, delete the integration, then remove it in the Marketplace (HACS), or after a manual installation delete the folder `custom_components/family_hub`, and restart.
2. In the Hub, revoke the token on the dashboard page. You can disable the account in **People**.

## Verified and not verified

Verified by automated tests: the client and conversions against the real Hub interface over TLS with a pinned certificate (panel token, writes, revocation), entity classes, pairing and diagnostics with stand-ins for the Home Assistant libraries (`deploy/ha-integration/tests`).

Verified in a real Home Assistant 2026.12.4 in a container, on an earlier revision of 1.3.0: loading the integration, pairing, entities, writes, cards from the bundled dashboards, a Hub outage, a revoked token and HTTPS with the fingerprint of a private authority.

The panel gate, downloading the integration from its repository and pairing through the gate were tried on 31 December 2026 in containers. The repository download called the Marketplace functions directly, not its screens.

**Not verified:** the gate from another physical device on the network, the macOS firewall, Docker Desktop, Linux, a computer with a public address, the Marketplace screens and its GitHub account connection, HACS in an older Home Assistant, being offered a new version, a real phone (delivery through Apple or Google and pressing a button on it), voice sentences, and the shopping and task cards on a physical tablet.
