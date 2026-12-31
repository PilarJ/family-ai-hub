"""The api and mapping modules against a real Hub listener. Run by the Go test
internal/panel (TestIntegrationClientAgainstHub), which gives the address, the
token of a panel account and the fingerprint of the certificate."""

import os
from datetime import date

import common  # noqa: F401
from custom_components.family_hub import mapping
from custom_components.family_hub.api import (AuthError, CertificateError, HubClient, HubError, fetch_fingerprint,
                                              normalize_url)

url, token = normalize_url(os.environ["HUB_URL"]), os.environ["HUB_TOKEN"]
fingerprint = os.environ["HUB_FINGERPRINT"]


def refused(kind, call, *args):
    try:
        call(*args)
    except kind as err:
        return err
    raise AssertionError(f"{call.__name__} was not refused with {kind.__name__}")


if os.environ.get("HUB_REVOKED"):
    refused(AuthError, HubClient(url, token, fingerprint).summary)
    raise SystemExit

assert fetch_fingerprint(url) == fingerprint, "another fingerprint than the Hub shows"
refused(CertificateError, HubClient(url, token).summary)
refused(CertificateError, HubClient(url, token, "00:" * 31 + "00").summary)

hub = HubClient(url, token, fingerprint)
assert hub.me()["profile"] == "panel"
summary = hub.summary()
assert summary["service"] is None and summary["calendar"], summary
tz = mapping.zone(summary)

task = mapping.task_items(summary)[0]
assert task["summary"] == "Vynést koš" and task["due"] == date(2026, 12, 30), task
assert refused(HubError, hub.complete_task, task["uid"], task["version"] + 1).status == 409
hub.complete_task(task["uid"], task["version"])
hub.add_task("Koupit svíčky", summary["space"], "2026-12-31")

hub.add_item(summary["shopping"]["add_to"], "mléko")
item = mapping.shopping_items(hub.summary())[0]
hub.check_item(item["uid"], item["version"])
assert mapping.shopping_items(hub.summary())[0]["status"] == "completed"
bought = mapping.shopping_items(hub.summary())[0]
assert refused(HubError, hub.uncheck_item, item["uid"], item["version"]).status == 409
hub.uncheck_item(bought["uid"], bought["version"])

events = [mapping.event(e) for e in hub.events(summary["today"], 7)]
assert [(e["summary"], e["start"], e["end"]) for e in events] == [("Výlet", date(2027, 1, 1), date(2027, 1, 3))], events

body = {"list": summary["shopping"]["add_to"], "items": [{"text": "chléb"}], "request_id": "same"}
hub.request("POST", "/v1/list-items", body)
hub.request("POST", "/v1/list-items", body)

after = hub.summary()
assert after["shopping"]["open"] == 2, after["shopping"]
assert [t["title"] for t in after["tasks"]["items"]] == ["Koupit svíčky"], after["tasks"]
refused(HubError, hub.act, "FAMILYHUB_DONE_nothing")
