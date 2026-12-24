import logging
import time
from uuid import uuid4

import pytest

from clients.signals import SignalType
from resources.enums import MessageContentType
from steps import messenger

OFFLINE_SECONDS = 15
# Shared by all items sent offline. The first MVDS backoff is about 72s, so one failed send still fits.
DELIVERY_TIMEOUT = 180


@pytest.mark.reliability
@pytest.mark.parametrize("backend_factory", [{"privileged": True}], indirect=True)
class TestOfflineSendDelivery:
    """Messages and edits sent while offline must arrive once the sender is back online (issue #8245)."""

    @pytest.fixture()
    def sender(self, backend_new_profile):
        return backend_new_profile("sender")

    @pytest.fixture()
    def receiver(self, backend_new_profile):
        return backend_new_profile("receiver")

    @staticmethod
    def _send(send_fn, text):
        return messenger.get_message_by_content_type(send_fn(text), MessageContentType.TEXT_PLAIN.value)[0]["id"]

    def _run_offline_send(self, sender, receiver, send_fn):
        online_text = f"online_{uuid4()}"
        with receiver.expect_signal(SignalType.MESSAGES_NEW, pattern=online_text, timeout=60):
            online_id = self._send(send_fn, online_text)

        offline_texts = [f"offline_{i}_{uuid4()}" for i in range(2)]
        edited_text = f"edited_{uuid4()}"
        expected = [*offline_texts, edited_text]

        start = len(receiver.received_signals[SignalType.MESSAGES_NEW])
        with messenger.node_offline(sender):
            for text in offline_texts:
                self._send(send_fn, text)
            sender.wakuext_service.edit_message(online_id, edited_text)
            time.sleep(OFFLINE_SECONDS)
            received = str(receiver.received_signals[SignalType.MESSAGES_NEW][start:])
            assert not [text for text in expected if text in received], "the sender was not really offline"

        back_online = time.monotonic()
        missing = []
        for text in expected:
            remaining = max(1, DELIVERY_TIMEOUT - (time.monotonic() - back_online))
            try:
                with receiver.expect_signal(SignalType.MESSAGES_NEW, pattern=text, timeout=remaining, start=start):
                    pass
                logging.info(f"{text} arrived within {time.monotonic() - back_online:.0f}s of reconnecting")
            except TimeoutError:
                missing.append(text)
        assert not missing, f"not delivered {DELIVERY_TIMEOUT}s after reconnecting: {missing}"

    def test_one_to_one_messages_sent_offline(self, sender, receiver):
        messenger.make_contacts(sender, receiver)
        self._run_offline_send(sender, receiver, lambda text: sender.wakuext_service.send_one_to_one_message(receiver.public_key, text))

    def test_group_messages_sent_offline(self, sender, receiver):
        messenger.make_contacts(sender, receiver)
        group_id = messenger.join_private_group(admin=sender, member=receiver)
        self._run_offline_send(sender, receiver, lambda text: sender.wakuext_service.send_group_chat_message(group_id, text))
