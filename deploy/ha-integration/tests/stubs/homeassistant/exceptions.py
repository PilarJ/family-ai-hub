import json
from pathlib import Path

_EN = json.loads((Path(__file__).resolve().parents[3] / "custom_components/family_hub/translations/en.json")
                 .read_text(encoding="utf-8"))


class HomeAssistantError(Exception):
    """As in Home Assistant, a translation key reads as its English message."""

    def __init__(self, *args, translation_domain=None, translation_key=None, translation_placeholders=None):
        if translation_key and not args:
            args = (_EN["exceptions"][translation_key]["message"].format(**(translation_placeholders or {})),)
        super().__init__(*args)
        self.translation_key = translation_key


class ConfigEntryAuthFailed(HomeAssistantError):
    pass
