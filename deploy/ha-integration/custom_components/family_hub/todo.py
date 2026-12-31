"""todo.hub_rodina and todo.hub_nakupy."""

from __future__ import annotations

from homeassistant.components.todo import TodoItem, TodoItemStatus, TodoListEntity, TodoListEntityFeature

from . import mapping
from .const import DOMAIN
from .entity import HubEntity
from .errors import translated


async def async_setup_entry(hass, entry, async_add_entities) -> None:
    coordinator = hass.data[DOMAIN][entry.entry_id]
    async_add_entities([FamilyTasks(coordinator), Shopping(coordinator)])


class _HubList(HubEntity, TodoListEntity):
    kind: str

    def __init__(self, coordinator, key: str, object_id: str) -> None:
        super().__init__(coordinator, "todo", key, object_id)

    def _rows(self) -> list[dict] | None:
        raise NotImplementedError

    @property
    def todo_items(self) -> list[TodoItem] | None:
        rows = self._rows() if self.available else None
        if rows is None:
            return None
        return [TodoItem(uid=r["uid"], summary=r["summary"], status=TodoItemStatus(r["status"]), due=r["due"])
                for r in rows]

    async def async_update_todo_item(self, item: TodoItem) -> None:
        current = next((r for r in self._rows() or [] if r["uid"] == item.uid), None)
        try:
            if current is None:
                raise mapping.Refused("item_gone")
            change = mapping.plan_change(current, item.summary, item.status, item.due, self.kind)
            if item.description:
                raise mapping.Refused("note_only_in_hub")
        except mapping.Refused as err:
            self.async_write_ha_state()  # show what the Hub has
            await self.coordinator.async_refresh()
            raise translated(str(err)) from err
        client = self.coordinator.client
        if change == "complete":
            await self.coordinator.async_write(client.complete_task, current["uid"], current["version"])
        elif change == "check":
            await self.coordinator.async_write(client.check_item, current["uid"], current["version"])
        elif change == "uncheck":
            await self.coordinator.async_write(client.uncheck_item, current["uid"], current["version"])


class FamilyTasks(_HubList):
    section = "tasks"
    kind = "tasks"

    def __init__(self, coordinator) -> None:
        super().__init__(coordinator, "family", "hub_rodina")

    def _rows(self):
        return mapping.task_items(self.summary) if self.summary else None

    @property
    def supported_features(self):
        # The due features make the card send the term it shows with a click,
        # so that a term changed meanwhile is noticed. Editing it is refused.
        features = (TodoListEntityFeature.UPDATE_TODO_ITEM | TodoListEntityFeature.SET_DUE_DATE_ON_ITEM
                    | TodoListEntityFeature.SET_DUE_DATETIME_ON_ITEM)
        if (self.summary.get("tasks") or {}).get("can_add"):
            features |= TodoListEntityFeature.CREATE_TODO_ITEM
        return features

    async def async_create_todo_item(self, item: TodoItem) -> None:
        due = mapping.due_text(item.due, mapping.zone(self.summary))
        await self.coordinator.async_write(self.coordinator.client.add_task, item.summary, self.summary["space"], due)


class Shopping(_HubList):
    section = "shopping"
    kind = "shopping"

    def __init__(self, coordinator) -> None:
        super().__init__(coordinator, "shopping", "hub_nakupy")

    def _rows(self):
        return mapping.shopping_items(self.summary) if self.summary else None

    @property
    def supported_features(self):
        features = TodoListEntityFeature.UPDATE_TODO_ITEM
        if (self.summary.get("shopping") or {}).get("add_to"):
            features |= TodoListEntityFeature.CREATE_TODO_ITEM
        return features

    async def async_create_todo_item(self, item: TodoItem) -> None:
        await self.coordinator.async_write(self.coordinator.client.add_item,
                                           self.summary["shopping"]["add_to"], item.summary)
