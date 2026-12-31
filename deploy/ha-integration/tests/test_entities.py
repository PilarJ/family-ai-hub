import asyncio
import json
import threading
import unittest
from unittest import mock
from datetime import date, datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

import common
from custom_components.family_hub import async_setup_entry, config_flow, diagnostics, mapping
from custom_components.family_hub.api import ConnectionFailed, HubClient, normalize_url
from homeassistant import config_entries
from homeassistant.components.todo import TodoItem, TodoItemStatus, TodoListEntityFeature
from homeassistant.core import Event, HomeAssistant
from homeassistant.exceptions import HomeAssistantError

TOKEN = "hubp_test-token"


def summary(**parts):
    base = {"generated_at": "2026-12-30T18:00:00Z", "time_zone": "Europe/Prague", "today": "2026-12-30",
            "space": "family", "calendar": False, "energy": False, "payments_30d": None, "memories_today": None,
            "tasks": {"today": 1, "overdue": 0, "next_due": "2026-12-30T21:00:00Z", "can_add": True, "more": False,
                      "items": [{"id": "t1", "version": 3, "title": "Koš", "due_date": "2026-12-30"}]},
            "shopping": {"open": 1, "add_to": "l1", "lists": [{"id": "l1", "name": "Nákup", "open": 1}],
                         "items": [{"id": "i1", "version": 1, "summary": "mléko", "list_id": "l1", "state": "open"},
                                   {"id": "i2", "version": 2, "summary": "sůl", "list_id": "l1", "state": "bought"}]},
            "service": None}
    base.update(parts)
    return base


class Hub(BaseHTTPRequestHandler):
    state: dict
    posts: list
    drop = 0  # this many writes lose their answer
    refuse = None

    def log_message(self, *args):
        pass

    def answer(self, status, body):
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def broken(self):
        """A part named in "broken" answers with a status, garbage or nothing."""
        for part, how in self.state.get("broken", {}).items():
            if part not in self.path:
                continue
            if how == "drop":
                self.close_connection = True
            elif isinstance(how, int):
                self.answer(how, {"error": {"message": "Chyba."}})
            else:
                self.answer(200, how)
            return True
        return False

    def do_GET(self):
        if self.broken():
            return
        if self.headers["Authorization"] != f"Bearer {TOKEN}":
            return self.answer(401, {"error": {"message": "Neplatný token."}})
        if self.path == "/v1/me":
            return self.answer(200, {"id": "p1", "display_name": "Nástěnka", "profile": self.state.get("profile", "panel")})
        if self.path.startswith("/v1/energy/recommendation"):
            return self.answer(200, {"available": True, "data": "complete", "start": self.state["start"],
                                     "computed_at": "2026-12-30T18:00:00Z"})
        if self.path.startswith("/v1/events") and "many" in self.state:
            # One occurrence a day, "many" of them; the Hub cuts off at the limit.
            query = parse_qs(urlsplit(self.path).query)
            first, days = date.fromisoformat(query["from"][0]), int(query["days"][0])
            per_day, limit = self.state["many"], int(query["limit"][0])
            rows = [{"id": "e", "occurrence": f"{day}-{n}", "title": "Kroužek", "all_day": True,
                     "start": day.isoformat(), "end": day.isoformat()}
                    for day in (first + timedelta(days=i) for i in range(days)) for n in range(per_day)]
            return self.answer(200, {"items": rows[:limit], "more": len(rows) > limit})
        if self.path.startswith("/v1/events"):
            return self.answer(200, {"items": [{"id": "e1", "title": "Výlet", "all_day": True, "start": "2026-12-31",
                                                "end": "2027-01-01", "place": "Hory"}], "more": False})
        return self.answer(200, self.state["summary"])

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.posts.append((self.path, body))
        if Hub.drop:
            Hub.drop -= 1
            self.close_connection = True
            return
        if Hub.refuse:
            return self.answer(409, {"error": {"message": Hub.refuse, "code": "version_conflict"}})
        self.answer(200, {})


class Entities(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        Hub.state, Hub.posts, Hub.drop, Hub.refuse = {"summary": summary()}, [], 0, None
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Hub)
        self.serve()
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        self.hass = HomeAssistant()

        async def forward(entry, platforms):
            pass

        self.hass.config_entries = type("E", (), {"async_forward_entry_setups": staticmethod(forward)})()
        self.entry = config_entries.ConfigEntry({"url": self.url, "token": TOKEN, "allow_insecure": True})
        await async_setup_entry(self.hass, self.entry)
        self.coordinator = self.hass.data["family_hub"]["entry1"]
        self.found = await common.entities(self.hass, self.entry)

    def serve(self):
        threading.Thread(target=self.server.serve_forever, args=(0.02,), daemon=True).start()

    async def asyncTearDown(self):
        self.server.shutdown()
        self.server.server_close()

    def e(self, entity_id):
        return self.found[entity_id]

    async def test_ids_and_numbers(self):
        self.assertEqual(
            {"todo.hub_rodina", "todo.hub_nakupy", "calendar.hub_rodina", "calendar.hub_terminy",
             "sensor.hub_ukoly_dnes", "sensor.hub_po_terminu", "sensor.hub_dalsi_termin",
             "sensor.hub_servis_do_30_dnu", "sensor.hub_platnosti_do_30_dnu", "sensor.hub_posledni_sync",
             "binary_sensor.hub_online"}, set(self.found))
        self.assertEqual(len({e.unique_id for e in self.found.values()}), len(self.found))
        self.assertEqual(self.e("sensor.hub_ukoly_dnes").native_value, 1)
        self.assertEqual(self.e("sensor.hub_po_terminu").native_value, 0)
        self.assertEqual(self.e("sensor.hub_dalsi_termin").native_value,
                         datetime(2026, 12, 30, 21, tzinfo=timezone.utc))
        # Not published is unavailable, not zero.
        self.assertFalse(self.e("sensor.hub_servis_do_30_dnu").available)
        self.assertIsNone(self.e("sensor.hub_servis_do_30_dnu").native_value)
        self.assertFalse(self.e("calendar.hub_rodina").available)
        self.assertTrue(self.e("calendar.hub_terminy").available)
        self.assertLessEqual(self.coordinator.update_interval, timedelta(seconds=30))

    async def test_outage_and_recovery(self):
        port = self.server.server_port
        self.server.shutdown()
        self.server.server_close()
        await self.coordinator.async_refresh()
        self.assertFalse(self.e("binary_sensor.hub_online").is_on)
        self.assertTrue(self.e("binary_sensor.hub_online").available)
        self.assertIsNone(self.e("sensor.hub_ukoly_dnes").native_value)
        self.assertFalse(self.e("sensor.hub_ukoly_dnes").available)
        self.assertIsNone(self.e("todo.hub_rodina").todo_items)
        self.assertIsNotNone(self.e("sensor.hub_posledni_sync").native_value)
        self.server = ThreadingHTTPServer(("127.0.0.1", port), Hub)
        self.serve()
        await self.coordinator.async_refresh()
        self.assertEqual(self.e("sensor.hub_ukoly_dnes").native_value, 1)

    async def test_writes(self):
        tasks, shopping = self.e("todo.hub_rodina"), self.e("todo.hub_nakupy")
        item = tasks.todo_items[0]
        self.assertEqual((item.uid, item.due), ("t1", date(2026, 12, 30)))
        item.status = TodoItemStatus.COMPLETED
        await tasks.async_update_todo_item(item)
        path, body = Hub.posts[-1]
        self.assertEqual((path, body["version"]), ("/v1/todos/t1/complete", 3))
        self.assertTrue(body["request_id"])
        milk, salt = shopping.todo_items
        milk.status, salt.status = TodoItemStatus.COMPLETED, TodoItemStatus.NEEDS_ACTION
        await shopping.async_update_todo_item(milk)
        await shopping.async_update_todo_item(salt)
        self.assertEqual([p for p, _ in Hub.posts[-2:]], ["/v1/list-items/check", "/v1/list-items/uncheck"])
        # Every change of a record says which version was on the screen.
        self.assertEqual([(b["ids"], b["version"]) for _, b in Hub.posts[-2:]], [(["i1"], 1), (["i2"], 2)])
        await shopping.async_create_todo_item(TodoItem(summary="chleba"))
        self.assertEqual(Hub.posts[-1][1]["list"], "l1")
        await tasks.async_create_todo_item(TodoItem(summary="Zalít", due=datetime(2026, 12, 31, 7, 0, tzinfo=timezone.utc)))
        self.assertEqual((Hub.posts[-1][1]["due"], Hub.posts[-1][1]["space"]), ("2026-12-31T08:00", "family"))

    async def test_refused_changes(self):
        tasks = self.e("todo.hub_rodina")
        before = len(Hub.posts)
        renamed = tasks.todo_items[0]
        renamed.summary = "jiné"
        with self.assertRaises(HomeAssistantError):
            await tasks.async_update_todo_item(renamed)
        self.assertEqual(len(Hub.posts), before)
        Hub.refuse = "Mezitím se změnilo."
        done = tasks.todo_items[0]
        done.status = TodoItemStatus.COMPLETED
        with self.assertRaisesRegex(HomeAssistantError, "Mezitím"):
            await tasks.async_update_todo_item(done)
        self.assertEqual(tasks.todo_items[0].status, TodoItemStatus.NEEDS_ACTION)

    async def test_late_return_is_refused_and_the_list_read_again(self):
        shopping = self.e("todo.hub_nakupy")
        salt = shopping.todo_items[1]
        salt.status = TodoItemStatus.NEEDS_ACTION
        # Meanwhile returned and bought again elsewhere.
        Hub.state["summary"] = summary()
        Hub.state["summary"]["shopping"]["items"] = [
            {"id": "i2", "version": 4, "summary": "sůl", "list_id": "l1", "state": "bought"}]
        Hub.refuse = "Mezitím se změnilo."
        with self.assertRaisesRegex(HomeAssistantError, "Mezitím"):
            await shopping.async_update_todo_item(salt)
        self.assertEqual(Hub.posts[-1][1]["version"], 2)
        self.assertEqual([(i.summary, i.status) for i in shopping.todo_items], [("sůl", TodoItemStatus.COMPLETED)])

    async def test_lost_answer_repeats_the_same_request(self):
        Hub.drop = 1
        await self.e("todo.hub_nakupy").async_create_todo_item(TodoItem(summary="vejce"))
        self.assertEqual(len(Hub.posts), 2)
        self.assertEqual(Hub.posts[0][1]["request_id"], Hub.posts[1][1]["request_id"])

    async def test_calendar(self):
        Hub.state["summary"] = summary(calendar=True)
        await self.coordinator.async_refresh()
        cal = self.e("calendar.hub_rodina")
        found = await cal.async_get_events(self.hass, datetime(2027, 1, 1, tzinfo=timezone.utc),
                                           datetime(2027, 1, 7, tzinfo=timezone.utc))
        self.assertEqual([(e.summary, e.start, e.end) for e in found], [("Výlet", date(2026, 12, 31), date(2027, 1, 2))])

    async def test_calendar_beyond_the_limit(self):
        Hub.state["summary"] = summary(calendar=True)
        Hub.state["many"] = 40  # 1 240 in a month, 500 fit in one answer
        await self.coordinator.async_refresh()
        cal = self.e("calendar.hub_rodina")
        start, end = datetime(2027, 1, 1, tzinfo=timezone.utc), datetime(2027, 1, 31, 12, tzinfo=timezone.utc)
        found = await cal.async_get_events(self.hass, start, end)
        self.assertEqual(len({e.uid for e in found}), 31 * 40)
        self.assertEqual(len(found), 31 * 40)
        # A day that does not fit is an error, never a part of it.
        Hub.state["many"] = 501
        with self.assertRaisesRegex(HomeAssistantError, "whole"):
            await cal.async_get_events(self.hass, start, end)
        await self.coordinator.async_refresh()
        self.assertFalse(cal.available)
        self.assertEqual(self.e("sensor.hub_ukoly_dnes").native_value, 1)
        # Unavailable is not empty: the question still gets the truth.
        with self.assertRaisesRegex(HomeAssistantError, "whole"):
            await cal.async_get_events(self.hass, start, end)
        Hub.state["many"] = 40
        self.assertEqual(len(await cal.async_get_events(self.hass, start, end)), 31 * 40)

    async def test_terms_have_every_occurrence(self):
        dog = [{"id": f"d{n}", "version": 1, "title": "Pes", "due_date": f"2027-01-0{n}"} for n in range(1, 8)]
        Hub.state["summary"]["tasks"]["terms"] = dog
        await self.coordinator.async_refresh()
        cal = self.e("calendar.hub_terminy")
        week = datetime(2027, 1, 1, tzinfo=timezone.utc), datetime(2027, 1, 7, 12, tzinfo=timezone.utc)
        self.assertEqual([e.uid for e in await cal.async_get_events(self.hass, *week)], [t["id"] for t in dog])
        # The list to tick stays as short as the Hub sends it.
        self.assertEqual(len(self.e("todo.hub_rodina").todo_items), 1)
        # Cut off: a range that reaches the cut is an error, never a part.
        Hub.state["summary"]["tasks"].update(terms=dog[:3], terms_until="2027-01-04")
        await self.coordinator.async_refresh()
        early = datetime(2027, 1, 1, tzinfo=timezone.utc), datetime(2027, 1, 2, 12, tzinfo=timezone.utc)
        self.assertEqual(len(await cal.async_get_events(self.hass, *early)), 2)
        with self.assertRaisesRegex(HomeAssistantError, "whole"):
            await cal.async_get_events(self.hass, *week)
        # A Hub without the field: what the list has, as before.
        Hub.state["summary"] = summary()
        await self.coordinator.async_refresh()
        all_days = datetime(2026, 12, 1, tzinfo=timezone.utc), datetime(2027, 2, 1, tzinfo=timezone.utc)
        self.assertEqual([e.uid for e in await cal.async_get_events(self.hass, *all_days)], ["t1"])

    async def test_calendars_do_not_answer_empty_without_data(self):
        start, end = datetime(2027, 1, 1, tzinfo=timezone.utc), datetime(2027, 1, 7, tzinfo=timezone.utc)
        for state in (summary(calendar=False), summary(calendar=True, service=None, tasks=None)):
            Hub.state["summary"] = state
            await self.coordinator.async_refresh()
            for name in ("calendar.hub_rodina", "calendar.hub_terminy"):
                if not self.e(name).available:
                    with self.assertRaises(HomeAssistantError, msg=name):
                        await self.e(name).async_get_events(self.hass, start, end)

    async def test_a_write_is_read_back_at_once(self):
        # The debounced request would leave the old state for ten seconds.
        async def later():
            raise AssertionError("debounced")
        self.coordinator.async_request_refresh = later
        await self.e("todo.hub_nakupy").async_create_todo_item(TodoItem(summary="vejce"))

    async def test_stale_card_is_refused(self):
        tasks = self.e("todo.hub_rodina")
        # The card shows the due date, so it sends it back, also without "add".
        Hub.state["summary"]["tasks"]["can_add"] = False
        await self.coordinator.async_refresh()
        self.assertTrue(tasks.supported_features & TodoListEntityFeature.SET_DUE_DATE_ON_ITEM)
        self.assertTrue(tasks.supported_features & TodoListEntityFeature.SET_DUE_DATETIME_ON_ITEM)
        self.assertFalse(tasks.supported_features & TodoListEntityFeature.CREATE_TODO_ITEM)
        shown = tasks.todo_items[0]
        for changed in ({"title": "Koš a sklo"}, {"due_date": "2026-12-31"}):
            Hub.state["summary"] = summary()
            Hub.state["summary"]["tasks"]["items"][0].update(version=4, **changed)
            await self.coordinator.async_refresh()
            click = TodoItem(uid=shown.uid, summary=shown.summary, due=shown.due, status=TodoItemStatus.COMPLETED)
            with self.assertRaisesRegex(HomeAssistantError, "meanwhile"):
                await tasks.async_update_todo_item(click)
        self.assertEqual(Hub.posts, [])

    async def test_optional_and_taken_back(self):
        Hub.state["summary"] = summary(payments_30d=2, tasks=None)
        await self.coordinator.async_refresh()
        self.assertEqual(self.e("sensor.hub_platby_do_30_dnu").native_value, 2)
        self.assertIsNone(self.e("todo.hub_rodina").todo_items)
        self.assertFalse(self.e("sensor.hub_po_terminu").available)

    async def test_recommendation_is_at_most_half_a_minute_old(self):
        Hub.state.update(summary=summary(energy=True), start="2026-12-30T20:00:00Z")
        self.entry.options = {"appliances": "pračka"}
        clock = datetime(2026, 12, 30, 18, tzinfo=timezone.utc)
        with mock.patch("homeassistant.util.dt.utcnow", lambda: clock):
            await self.coordinator.async_refresh()
            sensor = self.found["sensor.hub_doporuceny_start"]
            self.assertEqual(sensor.native_value.hour, 20)
            Hub.state["start"] = "2026-12-30T22:00:00Z"  # something changed in the Hub
            # Two polls later at the latest.
            for _ in range(2):
                clock += self.coordinator.update_interval
                await self.coordinator.async_refresh()
            self.assertEqual(sensor.native_value.hour, 22)

    async def test_an_optional_part_fails_alone(self):
        self.entry.options = {"appliances": "pračka"}
        Hub.state.update(summary=summary(calendar=True, energy=True), start="2026-12-30T20:00:00Z")
        clock = datetime(2026, 12, 30, 18, tzinfo=timezone.utc)
        answers = {
            "/v1/events": (500, 503, 429, 403, "drop", [], {"items": [{"id": "e"}], "more": False}),
            "/v1/energy": (500, 503, 429, 403, "drop", [], {"available": True}, {"available": True, "start": "brzy"}),
        }
        with mock.patch("homeassistant.util.dt.utcnow", lambda: clock):
            for part, hows in answers.items():
                for how in hows:
                    with self.subTest(part=part, how=how):
                        for broken in ({}, {part: how}, {}):
                            Hub.state["broken"] = broken
                            clock += timedelta(minutes=1)
                            await self.coordinator.async_refresh()
                            self.assertTrue(self.coordinator.last_update_success)
                            self.assertEqual(self.e("sensor.hub_ukoly_dnes").native_value, 1)
                            self.assertIsNotNone(self.e("todo.hub_rodina").todo_items)
                            self.assertIsNotNone(self.e("todo.hub_nakupy").todo_items)
                            down = bool(broken)
                            self.assertEqual(self.e("calendar.hub_rodina").available, not (down and part == "/v1/events"))
                            energy = self.found["sensor.hub_doporuceny_start"]
                            self.assertEqual(energy.available, not (down and part == "/v1/energy"))
                            energy.native_value, energy.extra_state_attributes
                        if part == "/v1/events":
                            Hub.state["broken"] = {part: how}
                            with self.assertRaises(HomeAssistantError):
                                await self.e("calendar.hub_rodina").async_get_events(
                                    self.hass, clock, clock + timedelta(days=1))

    async def test_login_and_the_overview_still_take_everything_down(self):
        self.entry.options = {"appliances": "pračka"}
        Hub.state.update(summary=summary(calendar=True, energy=True), start="2026-12-30T20:00:00Z")
        clock = datetime(2026, 12, 30, 18, tzinfo=timezone.utc)
        with mock.patch("homeassistant.util.dt.utcnow", lambda: clock):
            for broken in ({"/v1/events": 401}, {"/v1/energy": 401}, {"/v1/panel": 500}, {"/v1/panel": "drop"}):
                with self.subTest(broken=broken):
                    Hub.state["broken"] = broken
                    clock += timedelta(minutes=1)
                    await self.coordinator.async_refresh()
                    self.assertFalse(self.coordinator.last_update_success)
                    self.assertFalse(self.e("sensor.hub_ukoly_dnes").available)
                    self.assertFalse(self.e("calendar.hub_rodina").available)

    async def test_phone_action(self):
        forward = self.hass.bus.listeners["mobile_app_notification_action"][0]
        await forward(Event({"action": "SOMETHING_ELSE"}))
        await forward(Event({}))
        self.assertEqual(Hub.posts, [])
        Hub.drop = 2
        await forward(Event({"action": "FAMILYHUB_DONE_abc"}))
        self.assertEqual([p for p, _ in Hub.posts], ["/v1/notices/act"] * 3)
        self.assertEqual(len({b["request_id"] for _, b in Hub.posts}), 1)
        Hub.refuse = "Tlačítko už neplatí."
        with self.assertLogs("custom_components.family_hub", "WARNING") as logs:
            await forward(Event({"action": "FAMILYHUB_DONE_secret"}))
        self.assertNotIn("secret", "".join(logs.output))

    async def test_diagnostics_have_no_secrets_and_no_text(self):
        out = json.dumps(await diagnostics.async_get_config_entry_diagnostics(self.hass, self.entry), ensure_ascii=False)
        for secret in (TOKEN, "127.0.0.1", "mléko", "Koš", "Nákup"):
            self.assertNotIn(secret, out)

    async def test_flow(self):
        flow = config_flow.FamilyHubConfigFlow()
        flow.hass = self.hass
        self.assertEqual((await flow.async_step_user())["step_id"], "user")
        out = await flow.async_step_user({"url": self.url, "token": TOKEN})
        self.assertEqual(out["errors"], {"base": "insecure"})
        out = await flow.async_step_user({"url": self.url, "token": "bad", "allow_insecure": True})
        self.assertEqual(out["errors"], {"base": "invalid_auth"})
        out = await flow.async_step_user({"url": self.url + "/", "token": TOKEN, "allow_insecure": True})
        self.assertEqual((out["type"], out["data"]["url"]), ("create_entry", self.url))
        Hub.state["profile"] = "adult"
        out = await flow.async_step_user({"url": self.url, "token": TOKEN, "allow_insecure": True})
        self.assertEqual(out["reason"], "not_panel")
        Hub.state["profile"] = "panel"
        for source, step in (("reauth", "async_step_reauth_confirm"), ("reconfigure", "async_step_reconfigure")):
            again = config_flow.FamilyHubConfigFlow()
            again.hass, again.source, again.configured = self.hass, source, ("p1",)
            again.entry = config_entries.ConfigEntry({"url": self.url, "token": "old"})
            out = await getattr(again, step)({"url": self.url, "token": TOKEN, "allow_insecure": True})
            self.assertEqual((out["reason"], again.entry.data["token"]), ("updated", TOKEN))


class Plain(unittest.TestCase):
    def test_addresses(self):
        self.assertEqual(normalize_url(" https://hub.local:8470/ "), "https://hub.local:8470")
        for bad in ("hub.local", "ftp://x", "https://u:p@x", "https://x/path", "http://x", "https://x:port"):
            with self.assertRaises(ValueError, msg=bad):
                normalize_url(bad)

    def test_nobody_answers(self):
        with self.assertRaises(ConnectionFailed):
            HubClient("http://127.0.0.1:1", TOKEN, timeout=1).summary()

    def test_nanoseconds(self):
        self.assertEqual(mapping.moment("2026-12-30T18:00:00.123456789+01:00").microsecond, 123456)

    def test_a_service_with_a_task_is_in_the_calendar_once(self):
        tasks = {"items": [{"id": "t1", "title": "brzdy", "version": 1, "due_date": "2027-03-01"}]}
        service = {"items": [{"id": "p1", "title": "brzdy", "date": "2027-03-01", "task_id": "t1"},
                             {"id": "p2", "title": "olej", "date": "2027-04-01", "task_id": "gone"}]}
        found = mapping.deadlines({"time_zone": "Europe/Prague", "tasks": tasks, "service": service})
        self.assertEqual([e["uid"] for e in found], ["t1", "p2"])

    def test_a_moved_task_does_not_hide_the_term_of_maintenance(self):
        tasks = {"items": [{"id": "t1", "title": "brzdy", "version": 1, "due_date": "2027-03-15"},
                           {"id": "t2", "title": "olej", "version": 1, "due_at": "2027-03-01T08:00:00+01:00"}]}
        service = {"items": [{"id": "p1", "title": "brzdy", "date": "2027-03-01", "task_id": "t1"},
                             {"id": "p2", "title": "olej", "date": "2027-03-01", "task_id": "t2"}]}
        found = mapping.deadlines({"time_zone": "Europe/Prague", "today": "2027-01-01", "tasks": tasks, "service": service})
        self.assertEqual([e["uid"] for e in found], ["t1", "t2", "p1"])


if __name__ == "__main__":
    unittest.main()
