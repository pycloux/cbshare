"""RET: retention."""

import pytest
from playwright.sync_api import expect

from harness import ApiClient, totp_code
from ui import SYSTEM_MESSAGES, USER_MESSAGES, sign_in


def wrong_code(secret):
    return "000000" if totp_code(secret) != "000000" else "111111"


def user_messages(api) -> list[str]:
    """The text of every message but the system ones, which are kept apart."""
    return [m["body"] for m in api.messages() if m["kind"] != "system"]


@pytest.mark.case("RET-01")
@pytest.mark.parametrize("limit", [5, 20])
def test_only_the_latest_messages_are_kept(make_ready, client, limit):
    extra = ("--max-messages", str(limit)) if limit != 20 else ()  # 20 is the default
    r = make_ready(*extra)
    api = r.api().login(r.accounts, "script")
    page = sign_in(client(), r.url, r.accounts, "watcher")

    for i in range(1, limit + 1):
        api.post_text(str(i))
    expect(page.locator(USER_MESSAGES)).to_have_count(limit)
    api.post_text(str(limit + 1))

    # The oldest message disappears for everyone, at once.
    expect(page.locator(USER_MESSAGES)).to_have_count(limit)
    expect(page.locator(USER_MESSAGES).first.locator("pre.msg-body")).to_have_text("2")
    assert user_messages(api) == [str(i) for i in range(2, limit + 2)]

    page.reload()  # deleted on the server, not just hidden
    expect(page.locator(USER_MESSAGES)).to_have_count(limit)
    expect(page.locator(USER_MESSAGES).first.locator("pre.msg-body")).to_have_text("2")


@pytest.mark.case("RET-02")
def test_files_are_deleted_with_their_message(make_ready):
    r = make_ready("--max-messages", "5")
    api = r.api().login(r.accounts, "script")
    up = api.upload("small.txt", b"soon gone")
    assert up.status == 201, up.body
    href = f"/api/files/{up.body['file']['id']}"
    assert api.get(href).status == 200

    for i in range(5):
        api.post_text(f"push {i}")
    assert all(m.get("file") is None for m in api.messages())

    gone = api.get(href)
    assert gone.status == 404 and gone.body["error"] == "This message no longer exists."


@pytest.mark.case("RET-03")
def test_system_messages_have_their_own_limit(make_ready, client):
    r = make_ready("--max-messages", "5", "--max-system-messages", "2")
    api = r.api().login(r.accounts, "script")
    page = sign_in(client(), r.url, r.accounts, "watcher")
    up = api.upload("keep.txt", b"still here")
    assert up.status == 201, up.body
    for i in range(1, 5):
        api.post_text(str(i))
    expect(page.locator(USER_MESSAGES)).to_have_count(5)

    for i in range(4):  # more alerts than system messages are kept
        stranger = r.api(f"127.0.0.{i + 3}")
        assert stranger.post("/api/login", {"code": wrong_code(r.secret)}).status == 401

    # Only older alerts made room for them, in every browser.
    expect(page.locator(SYSTEM_MESSAGES, has_text="127.0.0.6")).to_have_count(1)
    expect(page.locator(SYSTEM_MESSAGES)).to_have_count(2)
    expect(page.locator(USER_MESSAGES)).to_have_count(5)
    assert api.get(f"/api/files/{up.body['file']['id']}").status == 200

    # And messages don't push out the alerts.
    for i in range(5, 11):
        api.post_text(str(i))
    bodies = [m["body"] for m in api.messages()]
    assert len(bodies) == 7 and bodies[2:] == ["6", "7", "8", "9", "10"], bodies
    assert all(b.startswith("Failed sign-in attempt") for b in bodies[:2]), bodies


@pytest.mark.case("RET-04")
def test_lowering_the_limit(make_ready, client):
    r = make_ready("--max-messages", "5")
    api = r.api().login(r.accounts, "script")
    r.accounts.secret("watcher")
    for i in range(1, 6):
        api.post_text(str(i))

    r.server.restart("--max-messages", "3", same_port=True)
    api = ApiClient(r.server.base_url).login(r.accounts, "script")
    assert len(user_messages(api)) == 5, "nothing is removed until the next message"
    page = sign_in(client(), r.server.base_url, r.accounts, "watcher")
    expect(page.locator(USER_MESSAGES)).to_have_count(5)
    expect(page.locator("#hint")).to_contain_text("latest 3 messages")

    api.post_text("6")
    expect(page.locator(USER_MESSAGES)).to_have_count(3)
    assert user_messages(api) == ["4", "5", "6"]
