SOURCE_REAUTH = "reauth"
SOURCE_RECONFIGURE = "reconfigure"


class ConfigEntry:
    def __init__(self, data, options=None, entry_id="entry1"):
        self.data, self.options, self.entry_id = data, options or {}, entry_id
        self.unload = []

    def async_on_unload(self, fn):
        self.unload.append(fn)



class Abort(Exception):
    pass


class _Flow:
    source = "user"
    entry = None
    configured = ()

    def __init_subclass__(cls, domain=None, **kwargs):
        super().__init_subclass__(**kwargs)

    def async_show_form(self, step_id, data_schema, errors=None, description_placeholders=None):
        return {"type": "form", "step_id": step_id, "errors": errors or {}, "placeholders": description_placeholders}

    def async_abort(self, reason):
        return {"type": "abort", "reason": reason}

    def async_create_entry(self, data, title=""):
        return {"type": "create_entry", "title": title, "data": dict(data)}


class ConfigFlow(_Flow):
    async def async_set_unique_id(self, unique_id):
        self.unique_id = unique_id

    def _abort_if_unique_id_configured(self):
        assert self.unique_id not in self.configured

    def _abort_if_unique_id_mismatch(self, reason):
        assert self.unique_id in self.configured, reason

    def _get_reauth_entry(self):
        return self.entry

    _get_reconfigure_entry = _get_reauth_entry

    def async_update_reload_and_abort(self, entry, data):
        entry.data = dict(data)
        return {"type": "abort", "reason": "updated"}


class OptionsFlow(_Flow):
    pass
