"""Names used across the integration."""

DOMAIN = "family_hub"

CONF_URL = "url"
CONF_TOKEN = "token"
CONF_FINGERPRINT = "fingerprint"
CONF_ALLOW_INSECURE = "allow_insecure"
OPT_APPLIANCES = "appliances"

# A change in the Hub must show on the dashboard within half a minute.
SCAN_SECONDS = 15
# The advice is computed, so only every second poll asks for it: 25 and not 30,
# so that a poll coming a moment early does not put it off to the third one.
ENERGY_SECONDS = 25
EVENT_DAYS = 62

ACTION_EVENT = "mobile_app_notification_action"
ACTION_PREFIX = "FAMILYHUB_"
