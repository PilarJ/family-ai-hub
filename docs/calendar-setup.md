# Connecting calendars: iCloud, Nextcloud, Google and ICS

Calendars from other services are connected by the **owner of the Hub** under **Calendar > Connections**.

> **Verified only against simulators.** CalDAV synchronization (iCloud, Nextcloud), Google Calendar and ICS
> subscription have not been tried with real accounts yet. Start with reading and allow writing only once you
> see that reading works correctly. Back up an important calendar at its service first.

When connecting, the Hub asks for your Hub password (for an account with external sign-in, a new sign-in).

## iCloud and Nextcloud (CalDAV)

1. For iCloud, create an **app-specific password** in the management of your Apple account. Your ordinary
   account password does not belong here.
2. Open **Connect iCloud or Nextcloud (CalDAV)**.
3. Fill in:
   - **Server address**: for iCloud `https://caldav.icloud.com`, for Nextcloud the address
     of your server,
   - **Name**: the sign-in name at that service,
   - **Password (for iCloud, an app-specific password)**,
   - **The server is on my home network**: tick it only if the server really is
     there,
   - **Your Hub password**.
4. **Connect**.
5. On the account page, select a calendar (see [Selecting a calendar](#selecting-a-calendar)).

## Google Calendar

You need your own OAuth client.

1. In Google Cloud Console create an OAuth client of the type **Web application** and enable
   **Calendar API**.
2. In the Hub open **Connect Google Calendar**, paste the **Client ID** and
   **Client secret**, enter your Hub password and choose **Continue**.
3. The account page shows the redirect address (it ends with `/calendar/google`). Add it to the client's
   authorized redirect addresses, exactly as written.
4. Back in the Hub choose **Sign in to Google** and allow access.
5. After returning, confirm **Finish connecting**.
6. Select a calendar.

The Hub asks for reading and editing events and for reading the list of calendars.

## ICS subscription (read only)

1. At the service that offers the calendar, copy its subscription address (`https` or `webcal`).
2. Open **Subscribe to a calendar by URL (ICS, read-only)**, enter
   **Address**, optionally **Name**, and choose **Connect**.
3. Select the calendar.

The address is usually secret: whoever knows it can read the calendar. The Hub stores it encrypted. You can
invalidate it at the service that issued it.

## Selecting a calendar

- **Calendar**: which of the offered ones.
- **Who will see it in the Hub**: the space. Choose carefully, everyone in it will see
  the events.
- **Days back** (default 30) and **Days ahead** (default 365): events outside this
  window are not loaded. At most ten years each way.
- **Start reading**.

The Hub creates a new calendar and at first only reads into it. Nothing is written to it from the Hub. You
can connect more calendars the same way.

## Two-way writing

On a calendar in the list of connections open **Allow writing**, confirm with your password
and choose **Allow writing**. This is not possible for ICS. From then on the Hub **changes and deletes
events** on the other side. You turn writing off with **Disable writing**.

What is transferred:

| | Read only | Both ways |
|---|---|---|
| New or changed event on the other side | appears in the Hub | appears in the Hub |
| Deletion on the other side | the event is cancelled in the Hub | the event is cancelled in the Hub |
| New, changed or cancelled event in the Hub | not possible in this calendar | is transferred to the other side |

The people on an event, notifications and the link to a task stay only in the Hub, and synchronization does
not overwrite them.

An event with properties the Hub cannot express is only displayed in the Hub, and you edit it at the original
service. Conversely, some repetitions from the Hub cannot be expressed in the other calendar (for example
even and odd weeks). The Hub says so on the connection.

## When it synchronizes

Roughly every 15 minutes, after an error in 30 minutes. Once a day everything is loaded again. You start it by
hand with **Sync now**. For every calendar you see **Direction**,
**Last success**, the counts from the last run and any error.

## Conflicts

If the same event changes on both sides while writing is on, the Hub does not choose by itself.
**Conflicting events** appears with a count. Open them and for each compare **In the Hub** and **On the other side**, then choose **Keep the Hub version** or **Keep the other version**.

## Outage or error

- A connection or sign-in error deletes nothing. The events in the Hub stay and the connection shows the
  reason. The Hub tries again.
- If the server suddenly returns an empty calendar that had events before, the Hub treats it as an error and
  deletes nothing. For an ICS subscription this holds only for 24 hours: if a valid calendar stays empty
  longer, the Hub believes it and cancels the events from the subscribed calendar on its side.
- If the owner of a shared calendar removes your right to only one event and their server then reports it as
  nonexistent, the Hub cannot tell this from a deletion and removes the event on its side.
- With Google, after access is revoked you sign in again with **Sign in again** on the
  account page.
- For a CalDAV account you save a new password in the **Accounts** section: open the account and
  choose **Change password**. The selected calendars and events stay. The page shows right
  away whether the new password works.

## Disconnecting

- **One calendar:** **Stop syncing > Disconnect calendar**. The events stay in the Hub and the calendar can be edited in the Hub again. Nothing is deleted
  on the other side.
- **A whole account:** open it in the **Accounts** section, **Remove account**, tick the
  confirmation. The Hub deletes the stored sign-in, the events stay.

Finally revoke access at the service too: delete the app-specific password, remove the app's access in your
Google account, or invalidate the ICS address.
