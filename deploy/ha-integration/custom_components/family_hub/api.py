"""Calls of the Hub over its private listener. Standard library only, no Home
Assistant, so that it can be tested against a real Hub.

The certificate of a home Hub usually comes from its own authority. It is never
accepted blindly: either the system trusts it, or its SHA-256 fingerprint is the
one the user compared and confirmed. A connection with another certificate is
closed before anything, the token included, is sent.
"""

from __future__ import annotations

import hashlib
import http.client
import json
import socket
import ssl
import uuid
from datetime import date, timedelta
from urllib.parse import urlencode, urlsplit

TIMEOUT = 15
MAX_BODY = 8 << 20
# The most one event_list answers, and the most questions for one range.
EVENT_LIMIT = 500
MAX_EVENT_REQUESTS = 64


class HubError(Exception):
    """The Hub refused; the message is the Hub's own text. A message of the
    integration itself has a key, under which Home Assistant translates it."""

    def __init__(self, message: str, status: int = 0, code: str = "", key: str = "") -> None:
        super().__init__(message)
        self.key = key
        self.status = status
        self.code = code


class AuthError(HubError):
    """The token is no longer good."""


class CertificateError(HubError):
    """The certificate is neither trusted nor the confirmed one."""


class ConnectionFailed(HubError):
    """Nobody answered."""


class IncompleteError(HubError):
    """There is more than can be read; a part is never passed off as all."""


def normalize_url(url: str, allow_insecure: bool = False) -> str:
    """The origin of the Hub, or ValueError."""
    parts = urlsplit(url.strip())
    if parts.scheme not in ("https", "http") or not parts.hostname:
        raise ValueError("invalid_url")
    if parts.scheme == "http" and not allow_insecure:
        raise ValueError("insecure")
    if parts.username or parts.password or parts.query or parts.fragment or parts.path not in ("", "/"):
        raise ValueError("invalid_url")
    parts.port  # raises ValueError for a port that is not a number
    return f"{parts.scheme}://{parts.netloc}"


def show_fingerprint(der: bytes) -> str:
    """The same form the Hub shows: AA:BB:..."""
    return ":".join(f"{b:02X}" for b in hashlib.sha256(der).digest())


def _unverified() -> ssl.SSLContext:
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    return context


def fetch_fingerprint(url: str, timeout: float = TIMEOUT) -> str | None:
    """None when the system already trusts the certificate, else what to compare.

    Only a TLS handshake happens; no request is sent.
    """
    parts = urlsplit(url)
    address = (parts.hostname, parts.port or 443)
    try:
        try:
            with socket.create_connection(address, timeout) as raw:
                with ssl.create_default_context().wrap_socket(raw, server_hostname=parts.hostname):
                    return None
        except ssl.SSLCertVerificationError:
            with socket.create_connection(address, timeout) as raw:
                with _unverified().wrap_socket(raw, server_hostname=parts.hostname) as tls:
                    return show_fingerprint(tls.getpeercert(binary_form=True))
    except OSError as err:
        raise ConnectionFailed("The Hub does not answer.", key="no_answer") from err


class _PinnedConnection(http.client.HTTPSConnection):
    def __init__(self, host: str, port: int | None, fingerprint: str, timeout: float) -> None:
        super().__init__(host, port, timeout=timeout, context=_unverified())
        self._fingerprint = fingerprint

    def connect(self) -> None:
        super().connect()
        # http.client writes the request only after connect returns.
        if show_fingerprint(self.sock.getpeercert(binary_form=True)) != self._fingerprint:
            self.close()
            raise CertificateError("The certificate of the Hub has changed.", key="certificate_changed")


class HubClient:
    def __init__(self, url: str, token: str, fingerprint: str | None = None, timeout: float = TIMEOUT) -> None:
        self._parts = urlsplit(url)
        self._token = token
        self._fingerprint = fingerprint
        self._timeout = timeout

    def _connection(self) -> http.client.HTTPConnection:
        host, port = self._parts.hostname, self._parts.port
        if self._parts.scheme == "http":
            return http.client.HTTPConnection(host, port, timeout=self._timeout)
        if self._fingerprint:
            return _PinnedConnection(host, port, self._fingerprint, self._timeout)
        return http.client.HTTPSConnection(host, port, timeout=self._timeout, context=ssl.create_default_context())

    def request(self, method: str, path: str, body: dict | None = None):
        headers = {"Authorization": f"Bearer {self._token}", "Accept": "application/json"}
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        connection = self._connection()
        try:
            connection.request(method, path, body=data, headers=headers)
            response = connection.getresponse()
            status, raw = response.status, response.read(MAX_BODY)
        except CertificateError:
            raise
        except ssl.SSLCertVerificationError as err:
            raise CertificateError("The certificate of the Hub is not trusted.", key="certificate_untrusted") from err
        except (OSError, http.client.HTTPException) as err:
            raise ConnectionFailed("The Hub does not answer.", key="no_answer") from err
        finally:
            connection.close()
        try:
            out = json.loads(raw) if raw else None
        except ValueError as err:
            raise ConnectionFailed("The answer of the Hub cannot be understood.", status, key="unreadable_answer") from err
        if status < 300:
            return out
        error = out.get("error", {}) if isinstance(out, dict) else {}
        message = error.get("message") or f"The Hub refused the request ({status})."
        key = "" if error.get("message") else "refused"
        if status == 401:
            raise AuthError(message, status, error.get("code", ""), key)
        if status >= 500:
            raise ConnectionFailed(message, status, error.get("code", ""), key)
        raise HubError(message, status, error.get("code", ""), key)

    def me(self) -> dict:
        return self.request("GET", "/v1/me")

    def summary(self) -> dict:
        return self.request("GET", "/v1/panel/summary")

    def events(self, start: str, days: int) -> list[dict]:
        """Every occurrence of the window, or IncompleteError.

        The Hub has no paging, so a window that does not fit is halved.
        """
        first = date.fromisoformat(start)
        # 366 days is the most one question may span.
        windows = [(first + timedelta(days=at), min(366, days - at)) for at in range(0, days, 366)]
        found: dict[tuple, dict] = {}
        asked = 0
        while windows:
            day, length = windows.pop()
            if asked == MAX_EVENT_REQUESTS:
                break
            asked += 1
            query = urlencode({"from": day.isoformat(), "days": length, "limit": EVENT_LIMIT})
            answer = self.request("GET", f"/v1/events?{query}")
            if not answer.get("more"):
                # An event over several days answers in both halves.
                found.update({(e["id"], e.get("occurrence")): e for e in answer["items"]})
            elif length > 1:
                half = length // 2
                windows += [(day, half), (day + timedelta(days=half), length - half)]
            else:
                break
        else:
            return list(found.values())
        raise IncompleteError("There are so many events in this period that the calendar cannot be read whole.", key="too_many_events")

    def recommendation(self, appliances: list[str]) -> dict:
        return self.request("GET", "/v1/energy/recommendation?" + urlencode({"appliances": ",".join(appliances)}))

    def write(self, path: str, body: dict, attempts: int = 2):
        """A repeated attempt carries the same request_id, so it happens once."""
        body = {**body, "request_id": uuid.uuid4().hex}
        for attempt in range(1, attempts + 1):
            try:
                return self.request("POST", path, body)
            except ConnectionFailed:
                if attempt == attempts:
                    raise

    def add_task(self, title: str, space: str, due: str | None = None):
        body = {"title": title, "space": space}
        if due:
            body["due"] = due
        return self.write("/v1/todos", body)

    def complete_task(self, task_id: str, version: int):
        return self.write(f"/v1/todos/{task_id}/complete", {"version": version})

    def add_item(self, list_id: str, text: str):
        return self.write("/v1/list-items", {"list": list_id, "items": [{"text": text}]})

    def check_item(self, item_id: str, version: int):
        return self.write("/v1/list-items/check", {"ids": [item_id], "version": version})

    def uncheck_item(self, item_id: str, version: int):
        return self.write("/v1/list-items/uncheck", {"ids": [item_id], "version": version})

    def act(self, action: str):
        return self.write("/v1/notices/act", {"action": action}, attempts=3)
