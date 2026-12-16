from clients.statusgo_container import PushNotificationServerContainer

# The server listed in /static/configs/pushfleetconfig.json, the default the backends start with.
DEFAULT_IDENTITY = "3e64442a0ba8a59b4d2dc7385cd4533a10e86dd644e7ec549cb92503787f5282"


class PushNotificationServer:
    container = None

    def __init__(self, gorush_port=8080, identity=DEFAULT_IDENTITY):
        self.gorush_port = gorush_port
        self.container = PushNotificationServerContainer(
            identity=identity,
            gorush_port=self.gorush_port,
        )

        self.data_dir = self.container.data_dir()
        self.container.start_health_monitoring()

        assert self.data_dir != ""

    def logs(self) -> str:
        container = self.container.container if self.container else None
        if container is None:
            raise RuntimeError("Push notification server container is not running")
        return container.logs().decode("utf-8", errors="replace")

    def shutdown(self):
        if self.container:
            self.container.shutdown()
