from enum import StrEnum


class SensorDeviceClass(StrEnum):
    TIMESTAMP = "timestamp"


class SensorStateClass(StrEnum):
    MEASUREMENT = "measurement"


class SensorEntity:
    pass
