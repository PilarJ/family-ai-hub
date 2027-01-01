# Connecting calendars: Google, Apple (iCloud), Nextcloud and ICS

Your calendar stays in Google or Apple. The Hub reads it, shows it to the family and to Claude, and adds, changes
and cancels events in it. There can be several calendars: common ones and those of single people.

Every **adult member** connects their own account under **Calendar > Connections** and manages only that one. The
**owner of the Hub** also sees and manages the accounts of others. Children, the panel and voice cannot connect
anything.

> **Verified only against simulators.** Synchronization with CalDAV (iCloud, Nextcloud), Google Calendar and ICS
> subscriptions, including the sign-in to Google, has not been tried with real accounts yet. Try it first on a
> calendar you can afford to lose, and back up an important one at its service.

## Which way to choose

**A. One account for everything.** The simplest when one person looks after the calendars.

1. In Google or Apple, keep a calendar for each purpose: for example *Family*, *School* and one for each member.
2. Share those that belong to somebody else to the one account the Hub will use, with the right to **change
   events**. In Google: the settings of the calendar, sharing with a person. In Apple: Calendar, the calendar's
   information, add a person.
3. Connect that one account in the Hub and tick all the calendars at once. At each choose **Who will see it in the
   Hub** and **Whose it is**: *common* for Family and School, the member for the others.

**B. Everybody their own.** Better when members want to keep their sign-in to themselves.

1. The owner connects the account with the common calendars.
2. Each adult signs in to the Hub as themselves and connects their own account. At their calendar they choose
   themselves in **Whose it is**, and the family space if the others should see it.
3. Connect a calendar shared among you **only once**, otherwise its events are read twice. In one space the Hub
   shows the same event once, in two spaces twice.

Children have no account to connect; their calendar goes through an adult's account, with the child in **Whose it
is**.

## Google Calendar

The owner prepares an OAuth client once. The other adults then only choose **Connect Google Calendar**,
**Continue** and **Sign in to Google**. The Hub never shows them the client secret (the client ID is part of the
address of Google's sign-in page, as with every application).

1. In Google Cloud Console create a project, enable the **Google Calendar API** and fill in the consent screen
   with the user type **External**.
2. **Publish the app (status "In production").** In the status "Testing" Google ends the sign-in after **7 days**
   and lets in only listed test users. An app for a few people you know works without Google's verification; Google
   warns about an unverified app when signing in. If you signed in while testing, sign in again after publishing.
3. Create an OAuth client of the type **Web application** and add the authorized redirect URI: the address of your
   Hub followed by `/calendar/google`. The page of the account in the Hub shows it exactly.
4. In the Hub open **Connect Google Calendar**, enter the **Client ID** and **Client secret**, confirm with your Hub
   password and choose **Continue**.
5. Choose **Sign in to Google**, allow access and confirm **Finish connecting**.
6. [Choose the calendars](#choosing-calendars).

**Which address Google accepts.** Only `https://` with a public domain, or `http://localhost` and
`http://127.0.0.1`. It refuses an IP address such as `192.168.1.10` and names such as `hub.local` or `hub.lan`. When
you open the Hub at such an address:

- give the Hub a public domain name with https (see [operations](operations.md)). The name may lead only into your
  home network: Google does not connect to it, only your browser does; or
- use Apple or Nextcloud, or a secret ICS address for reading, which need no redirect.

The address registered at Google must be the one set as the Hub's own address. Opening the Hub through
`localhost` helps only when that is its set address.

Google also ends a sign-in that has not been used for six months, or when you withdraw access in your account. The
connection then says so; choose **Sign in again** on the account page.

## Apple (iCloud) and Nextcloud

1. For iCloud, create an **app-specific password**: sign in at [account.apple.com](https://account.apple.com), choose
   **Sign-In and Security → App-Specific Passwords → Generate an app-specific password**. It requires two-factor
   authentication, and changing the main Apple password cancels it. Your ordinary password does not work here and does not belong here.
2. Open **Connect Apple (iCloud) or Nextcloud** and fill in:
   - **Server address**: `https://caldav.icloud.com` is filled in; for Nextcloud the address of your server,
   - **Sign-in name**: for iCloud the e-mail of your Apple Account,
   - **Password**: for iCloud the app-specific one,
   - **The server is in my home network**: only the owner of the Hub can tick this, and only when it is true,
   - **Your Hub password**.
3. **Connect** and [choose the calendars](#choosing-calendars).

## ICS subscription (read only)

1. At the service that offers the calendar, copy its subscription address (`https` or `webcal`).
2. Open **Subscribe to a calendar by URL (ICS, read-only)**, enter the address and choose **Connect**.
3. [Choose the calendar](#choosing-calendars).

The address is usually secret: whoever knows it can read the calendar. The Hub stores it encrypted. You can
invalidate it at the service that issued it.

## Choosing calendars

The account page lists everything the account offers. Tick the calendars you want and set at each:

- **Who will see it in the Hub**: the space. Choose carefully, everyone in it will see the events.
- **Whose it is**: *common*, or one person. Events in a person's calendar count as theirs in lists, overlaps and the
  morning summary. Nothing about it is written to the other side.
- **What the Hub may do**: *read and write*, or *read only*. Writing is offered only where the account has the
  right. With writing, the Hub **changes and deletes events** on the other side, so it asks for your Hub password
  (for an account with external sign-in, a new sign-in).

Then **Connect the ticked ones**. Under **More** you set how many days back (30) and ahead (365) are read, at most
ten years each way. Calendars connected earlier are marked; you can come back for others at any time.

Writing can be allowed or stopped later in the list of connections: **Allow writing**, **Disable writing**. ICS is
always read only.

## Where a new event goes

1. Into the calendar you or Claude name.
2. Otherwise, when the event is for a single person who has their own connected calendar, into that one. With
   several, into the one that is the default.
3. Otherwise into the **default** connected calendar of the space, else the one connected first. The first common
   calendar connected with writing becomes the default; change it on the page of the calendar, **Default for new
   events of this space**.
4. When the space has a connected calendar but the Hub may not write to any, the event is **refused** and the message
   names the calendar. The Hub does not put it aside into a calendar of its own.
5. A calendar only in the Hub is used only in a space with none connected (a subscription does not count).

Tell Claude: "Add the dentist to Eva's calendar on Tuesday at ten." "Which calendars do we have?"

## Two-way writing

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

A change made in the Hub, also by Claude, is sent within a few seconds; the event says when it is still waiting or
when sending failed. Changes made in Google, iCloud or Nextcloud are read every 5 minutes, an ICS subscription every
15 minutes. After an error the Hub waits 30 minutes, also with changes made meanwhile. Once a day everything is loaded
again. You start it by hand with **Sync now**. For every calendar you see **Direction**,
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

When a member's account in the Hub is disabled, their connections stop: nothing more is read or written.

Finally revoke access at the service too: delete the app-specific password, remove the app's access in your
Google account, or invalidate the ICS address.
