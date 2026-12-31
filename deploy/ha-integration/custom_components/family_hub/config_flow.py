"""Pairing in the browser of Home Assistant: address and token of the panel,
then the fingerprint of the certificate to compare. Reauthentication takes a new
token or a new certificate, reconfiguration a new address."""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

import voluptuous as vol
from homeassistant import config_entries
from homeassistant.core import callback

from .api import AuthError, CertificateError, HubClient, HubError, fetch_fingerprint, normalize_url
from .const import CONF_ALLOW_INSECURE, CONF_FINGERPRINT, CONF_TOKEN, CONF_URL, DOMAIN, OPT_APPLIANCES


class FamilyHubConfigFlow(config_entries.ConfigFlow, domain=DOMAIN):
    VERSION = 1

    def __init__(self) -> None:
        self._data: dict[str, Any] = {}

    @staticmethod
    @callback
    def async_get_options_flow(config_entry):
        return FamilyHubOptionsFlow()

    def _schema(self) -> vol.Schema:
        return vol.Schema({
            vol.Required(CONF_URL, default=self._data.get(CONF_URL, "https://")): str,
            vol.Required(CONF_TOKEN): str,
            vol.Optional(CONF_ALLOW_INSECURE, default=self._data.get(CONF_ALLOW_INSECURE, False)): bool,
        })

    async def _async_start(self, step: str, user_input: dict | None):
        errors = {}
        if user_input is not None:
            try:
                url = normalize_url(user_input[CONF_URL], user_input.get(CONF_ALLOW_INSECURE, False))
                self._data.update({CONF_URL: url, CONF_TOKEN: user_input[CONF_TOKEN].strip(),
                                   CONF_ALLOW_INSECURE: user_input.get(CONF_ALLOW_INSECURE, False),
                                   CONF_FINGERPRINT: None})
                if url.startswith("https://"):
                    self._data[CONF_FINGERPRINT] = await self.hass.async_add_executor_job(fetch_fingerprint, url)
                if self._data[CONF_FINGERPRINT]:
                    return await self.async_step_fingerprint()
                return await self._async_finish()
            except ValueError as err:
                errors["base"] = str(err) if str(err) in ("invalid_url", "insecure") else "invalid_url"
            except HubError as err:
                errors["base"] = _error_key(err)
        return self.async_show_form(step_id=step, data_schema=self._schema(), errors=errors)

    async def async_step_user(self, user_input: dict | None = None):
        return await self._async_start("user", user_input)

    async def async_step_fingerprint(self, user_input: dict | None = None):
        errors = {}
        if user_input is not None:
            try:
                return await self._async_finish()
            except HubError as err:
                errors["base"] = _error_key(err)
        return self.async_show_form(step_id="fingerprint", data_schema=vol.Schema({}), errors=errors,
                                    description_placeholders={"fingerprint": self._data[CONF_FINGERPRINT]})

    async def _async_finish(self):
        client = HubClient(self._data[CONF_URL], self._data[CONF_TOKEN], self._data[CONF_FINGERPRINT])
        me = await self.hass.async_add_executor_job(client.me)
        if me.get("profile") != "panel":
            return self.async_abort(reason="not_panel")
        await self.async_set_unique_id(me["id"])
        if self.source in (config_entries.SOURCE_REAUTH, config_entries.SOURCE_RECONFIGURE):
            entry = (self._get_reauth_entry() if self.source == config_entries.SOURCE_REAUTH
                     else self._get_reconfigure_entry())
            self._abort_if_unique_id_mismatch(reason="other_account")
            return self.async_update_reload_and_abort(entry, data=self._data)
        self._abort_if_unique_id_configured()
        return self.async_create_entry(title=me.get("display_name") or "Family Hub", data=self._data)

    async def async_step_reauth(self, entry_data: Mapping[str, Any]):
        self._data = dict(entry_data)
        return await self.async_step_reauth_confirm()

    async def async_step_reauth_confirm(self, user_input: dict | None = None):
        return await self._async_start("reauth_confirm", user_input)

    async def async_step_reconfigure(self, user_input: dict | None = None):
        if user_input is None:
            self._data = dict(self._get_reconfigure_entry().data)
        return await self._async_start("reconfigure", user_input)


def _error_key(err: HubError) -> str:
    if isinstance(err, AuthError):
        return "invalid_auth"
    if isinstance(err, CertificateError):
        return "certificate"
    return "cannot_connect"


class FamilyHubOptionsFlow(config_entries.OptionsFlow):
    async def async_step_init(self, user_input: dict | None = None):
        if user_input is not None:
            return self.async_create_entry(data=user_input)
        current = self.config_entry.options.get(OPT_APPLIANCES, "")
        return self.async_show_form(step_id="init", data_schema=vol.Schema({
            vol.Optional(OPT_APPLIANCES, description={"suggested_value": current}): str,
        }))
