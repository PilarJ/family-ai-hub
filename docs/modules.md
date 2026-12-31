# Family modules: tasks, shopping, calendar and more

A guide for everyone who uses the Hub at home. Connecting external calendars is described separately in
[calendar-setup.md](calendar-setup.md).

Labels are quoted as an English installation shows them ([one language per installation](operations.md#language)).

## How it works

**Switching modules on.** The owner of the Hub switches modules on under **All > Modules**.
Tasks, Calendar and Shopping lists are on from the start, the others are off. A module that is off disappears
from the menu, from notifications and from the tools for AI. Its data stays and returns when it is switched
on again.

**Where to find them.** **Tasks**, **Calendar**, **Shopping** and **Notifications** are in the main menu, the others are under **All** in the group **Family and home**. The **Today** page shows what is due today, and the field **Search the Hub** searches the records.

**Who sees what.** Most new records have the field **Who will see it**. The option
**Private (only me)** means nobody else sees the record. The record then carries a label,
for example **only you**, **parents** or **whole family**.

**Panel and microphone.** The wall panel and voice have their own accounts. They see only what someone
explicitly publishes to them from the family space, and never private, parental or sensitive records. The
owner sets up the dashboard in Home Assistant under **All > Dashboard in Home Assistant** ([home-assistant-integration.md](home-assistant-integration.md)). What another shared device may
show is set on its account under **Administration**. Bear in mind that whatever the panel shows or
the microphone says, everyone in the room sees and hears.

**Notifications.** You always find them in the Hub under **Notifications**. They reach a phone through the Home
Assistant app once you add and verify the phone:

1. **Notifications > Phones and quiet hours > Add a phone**, fill in
   **What you call it**.
2. **Send verification code**, then **Code from the phone** and
   **Verify**.

The text on the phone is generic (without details) unless it concerns a non-sensitive record from the family
space. Buttons directly in the phone notification need the `family_hub` integration
([home-assistant-integration.md](home-assistant-integration.md)).

While the Hub has only a local address (`127.0.0.1` or `localhost`, as it is after installation), a phone
notification has no link: the phone would open itself with it. A private notification only says that the
details are in the Hub on the computer where it runs, and the Hub says so in advance on the phones page and on
scheduled notifications. Buttons on family notifications keep working. The panel gateway for Home Assistant
does not let the Hub's web pages onto the network, so it does not add a link.

**Quiet hours** (by default 21:00 to 07:00) are set by everyone for themselves on the same page, fields **From** and **To**. A notification that would fall into them waits until they end. A time someone chose
exactly is not moved. An identical start and end switches quiet hours off.

**Postponing.** In **Notifications** items have the buttons **Snooze 15 minutes** and
**Read**. Longer postponements are on a task, in its **Notifications** section. A notification that
could not be delivered in time is marked as missed. After how many minutes is set by the owner on the phones
page.

**AI chat.** The example sentences below work when you have Claude connected to the Hub
([connecting.md](connecting.md)). If your account has a restricted list of tools, the owner has to allow it
the new tools under **Administration**.

## Tasks and reminders

For what someone has to do, once or repeatedly.

- **Quick entry:** **Tasks > New task**, optionally **Day**, **The time**,
  **Who will see it**, **Remind**, then **Add**. A time alone means today. A notification
  needs a time.
- **Detailed entry:** the link **More details**. Here you find **Who should do it**, **It is enough if one does it** or **Each of those chosen separately**, **Repetition** and
  **Sensitive: never on the shared panel or by voice**. You save
  with **Create task**.
- **Completing:** open the task and choose **Done**. If it was done on another day, fill in
  **We did it on another day**.
- **Editing a series:** when editing a task you choose **Only this occurrence**,
  **This and following** or **The whole series**. Completed occurrences do not
  change. Cancelling has the same choice (**Cancel task**, Cancel task, or **End repetition**, End
  repetition). You skip one occurrence with **Skip this time**.
- **Templates:** **Task templates** (waste collection, dog care, things for clubs, changing tyres, filter replacement) are off and create nothing by themselves. **Pre-fill the form** only prepares an entry that you adjust and save.

Tell Claude: "Add picking up a parcel for me tomorrow at eight." "Remind the family about the bins every other
Tuesday at 6 pm." "What do I have to do today?"

**Who sees it:** a task without a chosen space is private. A shared task is seen by everyone in that space.

**Limits:** a task is not a calendar event. You block time for it on an open task with
**Block time in the calendar** (needs Calendar switched on). One task has at most
one such event; the task page then shows **Blocked time in the calendar**
instead of the button. The form is pre-filled with the day and time from the task. If you do not change them,
the Hub takes them over from the task (including a shifted time) and does not write them into a calendar that
more people see than the task; the task's sensitivity passes to the event. A day or time you change yourself
is your own choice.

## Calendar

Events with a start and an end: meetings, clubs, visits.

- **Entry:** **Calendar > New event**. Fill in **Title**, **Calendar**, **Date**,
  **Start time** (empty means all day), optionally **Place**, **For whom**,
  **Who picks up**, **Notification** and **Repetition**, then **Save**. Without a
  selected notification none arrives.
- **Preparation:** the option **Create a preparation task a day ahead** creates a task "Preparation: …" (needs Tasks switched on).
- **Overview:** switch between **Week** and **Month**. An event with a collision has the
  section **Overlaps with**.
- **Editing:** on the event page **Edit**, for a series **Change**:
  **only this occurrence**, **this and following**, **the whole series**. Cancelling is under **Cancel event**.
- **Your own calendar:** **Calendars > New calendar** with a name and the choice
  **Who will see it**.

Tell Claude: "Matty has swimming on Thursday from 4 to 5, Eva picks him up." "Block two hours for me on
Wednesday morning for the tax paperwork task." "What are we doing at the weekend?"

**Who sees it:** whoever has access to the calendar. Blocked time that took its name or date from a task is
shown by the panel and voice only if they can see that task too. Sensitive events and calendars are neither on
the panel nor in voice.

**Limits:** the Hub does not write into a calendar connected read only. One day in the overview shows at most
50 events; when there are more, the page says the list is not complete.

## Shopping lists

What to buy, together and without typing it twice.

- **The first list** is created in the web through **Shopping > New list**: **Name**,
  **Who will see it**, **Create**.
- **Adding:** open the list, type into the field **What to buy** for example
  `2 l milk, 10 pcs rolls` and choose **Add**. Under **Section**
  you can add the shop department.
- **Bought:** tap the item. You bring it back through **Bought > Put back**.
- **Correction:** the **Edit** link on an item (quantity, unit, note, **Remove from the list**).
- **Similar items:** when the Hub offers them, choose **Merge**.
- **Bring back the last bought or removed** brings back the last such
  batch of items. It does not undo the last addition. If other shopping was added or returned in the meantime,
  nothing is brought back and you see the current state.

Tell Claude: "Add two milks and half a kilo of flour to the shopping." "What do we need to buy?"

**Day overview:** the `agenda_get` tool (so also the question "What is on for me today?") returns today's
planned meals and the lists with something to buy too, only to those who may read them.

**Who sees it:** according to the list's space. A child account in the family may add and tick off, but not
edit or delete items.

**Limits:** the Hub orders and buys nothing. The web needs a connection to the Hub: without a signal it does
not store changes or send them later by itself. A button press that arrives late does not overwrite someone
else's newer change, and the Hub shows the current state. If some of an item was added or it changed in the
meantime, an older tick does not take it off the list. The time when a change really happened (`at`) can be
sent only by a REST or MCP client that queues changes itself.

## Meal plan

What will be cooked and what is missing for it.

- **Plan:** **All > Meal plan**, on a day **Plan**: **When**, **Recipe** or **Or just the name of the meal**, **Servings**, **Save**.
- **Recipe:** **Recipes > New recipe**. Write ingredients one per line as
  `200 g flour | gluten`: after the vertical bar is which of the watched substances the
  ingredient contains. A dash (`salt | -`) means none of them. If you do not know, leave the bar out
  (`2 eggs`) and the composition stays unknown.
- **Shopping:** **Check the shopping** shows what is missing and who will see the target list.
  It is written to the list only after **Confirm and add to the list**. By
  itself the Hub picks only a list from the same space as the meal plan; a family list for a private meal plan
  you have to pick yourself. If the list, plan or supplies change between preview and confirmation, the
  confirmation is rejected and you open the preview again. Without the Shopping module (or without rights to
  it) the meal plan keeps working, only nothing is written.
- **Supplies and restrictions:** the link of the same name. Confirmed supplies are subtracted from shopping.
  For a restriction you fill in **Who it applies to** and **What they must not have**.
  Bought goods that you then confirm as supplies are subtracted from shopping only once.

Tell Claude: "There will be pancakes for dinner on Friday." "Show me what we still need to buy for the meal
plan."

**Who sees it:** according to the space. Dietary restrictions are shown on the panel and by voice only with
**May be shown on the panel and read by voice** ticked. Adults enter them.

**Limits:** the Hub does not guess composition or supplies. Do not treat unknown composition as safe.

## Morning digest

One message about what is coming today.

- **All > Digest** shows the digest right away. **Family digest** contains only
  what the whole family may hear, **My digest** your own things too.
- **Settings:** **Send the morning digest**, **Time** (default 07:00), **Days**, **What to include**, **Where to** (**only to the Hub inbox** or **also to my phone**), **Weather from Home Assistant**, **Save**.

Tell Claude: "What is on for me today?" "What is today's digest for the family?"

**Who sees it:** everyone gets a digest according to what they can see. Children's chores according to the
rights of the children's board. Weather and energy from the household only with the right to read the
household. Of energy, the panel and voice hear only the recommended start times of published appliances.

**On the phone:** the full text is sent only if everything is family-wide, nothing is sensitive and the values
from the household may also be heard by the voice assistant. Otherwise a generic message arrives and you find
the digest in the Hub.

**Limits:** sending is off until you switch it on. If one of the selected sources fails, the digest says what
is missing. If prices or the forecast do not cover the whole rest of the day, it states the covered periods.
After a longer outage only today's digest arrives; older ones stay in the inbox as missed, without content.

## Garage and servicing

Cars, bikes, the boiler and other devices, their servicing and due dates.

- **Adding:** **All > Garage and servicing > Add a car or device**.
- **Servicing:** on the card **Record a service**: **What was done**, **Day**,
  optionally who, part, odometer, price; **Record**.
- **Maintenance plan:** **New maintenance plan**: by date, number of months, kilometres or
  engine hours. The Hub creates a task when the time comes.
- **Odometer or engine hour reading:** the form of the same name, **Record reading**.
- **Validity and warranties:** roadworthiness inspection (STK), insurance, motorway vignette, warranty, field
  **Valid until**.

Tell Claude: "Record a service: the blue car has new front wipers." "When was the oil last changed in the blue
car?"

**Who sees it:** according to the card's space. Adults create and edit cards.

**Limits:** the Hub does not invent intervals, you enter them. A validity date on its own (for example STK)
sends no notification. The **Remind me** link at a validity (needs Tasks switched on) pre-fills a
new task with that date; it is created when you save it, and you choose the notification lead yourself. You
see an approaching date on the **Today** page and in the morning digest.

## Inventory

Where things are at home and what is lent to whom.

- **Entry:** **All > Inventory > Record a thing or place**: **Type** (house,
  room, cabinet, box, thing), **Where it is**; **Record**.
- **Search:** the field **Where is…**, **Find**.
- **Moving:** on the card **Move > Where to**.
- **Lending:** **Lend to**, **Return by**, **Record loan**. After it
  comes back, **It has been returned**.
- **Photo:** **Take or choose a photo**, **Upload**.

Tell Claude: "Where is the tent?" "The tent is now in the green box in the cellar."

**Who sees it:** according to the space. The place you put a thing in must be visible to everyone who sees the
thing.

**Limits:** the Hub knows only what someone entered. The return notification goes to whoever recorded the
loan, and only if a date is filled in.

## Documents and warranties

Dates of contracts, insurance policies, inspections and warranties, with attached files.

- **Document:** **All > Documents and warranties > New document**: **Type**, **Title**, **Valid until**,
  **Cancel no later than**, **Who will see it**; **Save**. You add a
  file on the card through **Take a photo or attach**.
- **The document number** is hidden, **Show the full number** reveals it.
- **Renewal:** **Replace with a new document**.
- **Warranty:** **Warranties and claims > New warranty**: purchase date,
  shop, **Warranty until** or the length in months.
- **Claim:** on the warranty card **Fault**, **Record claim**, then you move
  its state along. **Create task** prepares a task for the warranty.

Tell Claude: "How long is the washing machine under warranty?" "When is the latest we can cancel the home
insurance?"

**Who sees it:** without a choice only you. Documents are neither on the panel nor in voice. Notifications
(for a document 30 days ahead and on the day, for a warranty 30 and 7 days ahead, unless you change it) go to
the author of the record.

**Limits:** the Hub does not read text from scans and cancels nothing for you.

## Energy assistant

Advises when to run an appliance. It only advises.

- **Settings** (owner only): **Energy > Energy settings**, select the Home Assistant
  entities you have allowed, and **Confirm settings**. An empty field means "I don't
  know".
- **Appliances** (added by the owner): the link **Appliances**, name and power consumption
  profile.
- **Advice:** in **When to start** select the appliance, **Done by** and
  **Advise me**.
- **Reminder:** next to the recommended time **Remind me** (needs Tasks switched on).

Tell Claude: "When should I start the washing machine today so it is done by eight in the evening?"

**Who sees it:** adults see the page and the plans. The panel and voice can say only the recommended start.

**Limits:** the Hub switches nothing on. It does not treat missing data as zero, so the advice depends on what
you have filled in. The estimated saving is only an estimate.

## Pets

Who fed, who walked, when is the vet.

- **Adding:** **All > Pets > Add pet**: **Name**, **Species**. A pet belongs to the family
  space.
- **Renaming and sensitivity:** plans and open tasks take over the new name and setting, their dates stay.
- **Record:** on the card a button for feeding or walking, optionally **Extra portion**.
- **Skipping or vet:** **Another record**.
- **Regular care:** **Add to the plan**, **Save plan**. Completing the task
  is also the record. One meal or walk has one plan; a new plan does not ask again for care already recorded
  today. Care recorded as done cannot be skipped in the task until you delete the record.
- **Vaccinations and dates:** **Confirmed date**, **Save date**.
- **Supplies:** how much is left and at what level to warn. When the supply drops to that amount,
  **running low** appears and the parents get one notification; the next one only after restocking
  and a new drop.

Tell Claude: "Has Rex had his dinner yet?" "Record that Rex was walked this morning."

**Who sees it:** the family. A published panel does not show notes, dates or supplies.

**Limits:** "no record" does not mean it did not happen. The Hub does not deduct supplies by itself, you enter
the amount.

## Children's chores

Picture chores, points and rewards. The child needs their own account.

- **New chore** (parent): **All > Chores > New chore**: **Name**, **Picture**,
  **For whom**, **Points**, **Repetition**; **Add chore**.
- **Completing** (child): the **Done** button. **Back** undoes a mistake.
- **Approval** (parent): under **To approve**, **Approve** or **Send back**. If
  the next repetition is already done, a returned completion does not reopen, only no points are added for it.
- **Rewards:** a parent adds them in **Rewards**, the child chooses **I want**, the parent
  **Give** or **Not now**.
- **Correcting points:** **Adjust points** with a reason.

Tell Claude: "Add a daily chore for Matty to tidy up his toys for two points." "What does Matty still have
to do today?"

**Who sees it:** a child only their own chores and points, parents all children. A published panel shows
neither points nor rewards.

**Limits:** points exist only inside the Hub, they are not money or pocket money.

## Subscriptions

Recurring payments and the last day to cancel.

- **Adding:** **All > Subscriptions > Add subscription**: **Service**, **Amount**, **How often**, **Next payment**, **Who will see it**, optionally
  **Trial period until** and **Last day to cancel**;
  **Add**.
- **Overview:** **Running ones converted** and **Payments in the coming year**.
- **Price change:** **Change price** with the date from which it applies.
- **End:** **Pause**, **Resume** or **End**.

Tell Claude: "What do we pay monthly?" "Record a music subscription for 169 crowns a month, next payment on
the first."

**Who sees it:** according to the space. Notifications about the last day to cancel and the end of a trial go
to whoever manages the service (by default the author of the record), 7 days ahead and on the day.

**Limits:** the Hub pays and cancels nothing. You cancel the service with the provider yourself. It does not
add up different currencies.

## Family memories

Photos and stories on a timeline and in albums.

- **Adding:** **All > Memories > Add moment**: **Caption**, **When**, a photo,
  **Place**, **People**, **Tags**; **Save**. The date may be approximate, for example
  `c. 1998`.
- **Album:** **Create an album**, on a memory **Add to album**.
- **Search:** **Timeline** (text and year), **On this day**.
- **Anniversaries:** **Notify me on the anniversary** (only with an exact date).
- **Download:** **Download the originals I can see (zip)** or
  **Download album (zip)**.

Tell Claude: "Record a memory: Matty rode a bike for the first time, 14 July." "What happened on this day in
the past?"

**Who sees it:** according to the space. Sharing an album shows nobody items they could not see before. Shared
devices do not get originals.

**Limits:** the form accepts JPEG, PNG and GIF, a file of at most 20 MB. Previews contain no location or
camera data, but a downloaded original does if the file had it. The dashboard in Home Assistant shows no
photos.
