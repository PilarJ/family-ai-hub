# Family AI Hub for Home Assistant

An integration that adds family tasks, shopping, calendar and due dates from your own Family AI Hub installation to Home Assistant. Everything runs on the home network; no data goes to the cloud.

## What you need

- Home Assistant 2024.12 or newer.
- Family AI Hub **1.3.0** or newer that Home Assistant can reach on the network.
- A dashboard account in the Hub and its token: **All → Dashboard in Home Assistant**.

## Installation

1. Open the dialog for adding a custom repository:
   - Home Assistant 2026.11 and newer: **Settings → Marketplace**,
   - older versions with [HACS](https://www.hacs.xyz/): **HACS**.
2. In the menu (three dots), choose **Custom repositories**, enter `https://github.com/PilarJ/family-ai-hub-ha` and the type **Integration**.
   Home Assistant asks you once to connect a GitHub account first (a free one is enough).
3. Find **Family AI Hub**, download it and restart Home Assistant.
4. **Settings → Devices & services → Add integration → Family AI Hub.** Enter the address and the token from the Hub.
5. The integration shows the certificate fingerprint. Confirm it only if it is the same as on the dashboard page in the Hub.

Home Assistant then offers new versions on its own.

Manual installation: copy the folder `custom_components/family_hub` into `config/custom_components/` and restart. A version installed this way does not update itself.

## What it adds

| Entity | What it shows |
| --- | --- |
| `todo.hub_rodina` | tasks, can be added and completed |
| `todo.hub_nakupy` | shopping, items can be added, ticked off and put back |
| `calendar.hub_rodina` | events of the Hub calendar |
| `calendar.hub_terminy` | due dates of tasks (including all prepared repetitions), services and expiry dates |
| `sensor.hub_ukoly_dnes`, `sensor.hub_po_terminu`, `sensor.hub_dalsi_termin` | counts and the nearest due date |
| `sensor.hub_servis_do_30_dnu`, `sensor.hub_platnosti_do_30_dnu` | what is coming up |
| `binary_sensor.hub_online`, `sensor.hub_posledni_sync` | connection to the Hub |

The integration sees only what the owner publishes for the dashboard in the Hub, never private or sensitive records. Changes from the Hub show within 30 seconds. When the Hub does not respond, the entities are unavailable. When only the event calendar or the energy recommendation fails, only that is unavailable; tasks, shopping and numbers keep working.

Ready-made dashboards are in the `lovelace` folder, an example morning summary is in `automations`.

## Licence

MIT.
