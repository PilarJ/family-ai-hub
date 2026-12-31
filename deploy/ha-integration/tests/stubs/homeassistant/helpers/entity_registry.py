class _Registry:
    def __init__(self):
        self.entities = {}  # (platform, unique_id) -> entity_id

    def async_get_entity_id(self, platform, domain, unique_id):
        return self.entities.get((platform, unique_id))

    def async_remove(self, entity_id):
        self.entities = {k: v for k, v in self.entities.items() if v != entity_id}


def async_get(hass):
    if not hasattr(hass, "entity_registry"):
        hass.entity_registry = _Registry()
    return hass.entity_registry
