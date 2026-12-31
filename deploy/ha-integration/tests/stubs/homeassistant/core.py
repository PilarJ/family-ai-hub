import asyncio


def callback(fn):
    return fn


class Event:
    def __init__(self, data):
        self.data = data


class Bus:
    def __init__(self):
        self.listeners = {}

    def async_listen(self, name, fn):
        self.listeners.setdefault(name, []).append(fn)
        return lambda: self.listeners[name].remove(fn)


class HomeAssistant:
    def __init__(self):
        self.data = {}
        self.bus = Bus()
        self.config_entries = None

    async def async_add_executor_job(self, fn, *args):
        return await asyncio.get_running_loop().run_in_executor(None, fn, *args)
