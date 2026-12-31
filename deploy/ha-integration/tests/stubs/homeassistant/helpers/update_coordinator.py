from ..exceptions import ConfigEntryAuthFailed
from homeassistant.exceptions import HomeAssistantError


class UpdateFailed(HomeAssistantError):
    pass


class DataUpdateCoordinator:
    def __init__(self, hass, logger, config_entry, name, update_interval):
        self.hass, self.update_interval = hass, update_interval
        self.data, self.last_update_success, self.auth_failed = None, True, False
        self._listeners = []

    async def async_refresh(self):
        try:
            self.data = await self._async_update_data()
            self.last_update_success = True
        except (UpdateFailed, ConfigEntryAuthFailed) as err:
            self.last_update_success = False
            self.auth_failed = isinstance(err, ConfigEntryAuthFailed)
        for fn in list(self._listeners):
            fn()

    async_request_refresh = async_config_entry_first_refresh = async_refresh

    def async_add_listener(self, fn):
        self._listeners.append(fn)
        return lambda: self._listeners.remove(fn)


class CoordinatorEntity:
    def __init__(self, coordinator):
        self.coordinator = coordinator

    @property
    def available(self):
        return self.coordinator.last_update_success

    @property
    def unique_id(self):
        return self._attr_unique_id

    def async_write_ha_state(self):
        pass
