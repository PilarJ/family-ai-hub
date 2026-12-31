class Schema:
    def __init__(self, schema):
        self.schema = schema


class _Key(str):
    def __new__(cls, key, default=None, description=None):
        return str.__new__(cls, key)


Required = Optional = _Key
