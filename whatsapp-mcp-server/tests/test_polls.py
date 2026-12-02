"""Tests for polls: create_poll talks to a fake bridge, get_poll_results reads a temp messages.db.

Nothing here reaches the bridge or WhatsApp.
"""

import hashlib
import json
import sqlite3

import pytest

import main as mcp_main
import whatsapp

POLL_ID = "3EB0POLL00000001"
CHAT = "120363000000000009@g.us"


class DummyResponse:
    def __init__(self, status_code=200, payload=None, text=""):
        self.status_code = status_code
        self._payload = payload
        self.text = text

    def json(self):
        if self._payload is None:
            raise ValueError("not json")
        return self._payload


def _capture_post(monkeypatch, response):
    calls = []

    def fake_post(url, json, headers=None, **kwargs):
        calls.append({"url": url, "json": json, "kwargs": kwargs})
        return response

    monkeypatch.setattr(whatsapp.requests, "post", fake_post)
    return calls


def _h(option: str) -> str:
    return hashlib.sha256(option.encode("utf-8")).hexdigest()


@pytest.fixture
def poll_db(tmp_path, monkeypatch):
    db_path = tmp_path / "messages.db"
    conn = sqlite3.connect(db_path)
    # The tables the bridge creates (whatsapp-bridge/polls.go).
    conn.executescript(
        """
        CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
        CREATE TABLE polls (
            message_id TEXT NOT NULL, chat_jid TEXT NOT NULL, sender TEXT, question TEXT NOT NULL,
            options TEXT NOT NULL, selectable_count INTEGER NOT NULL DEFAULT 0, timestamp TIMESTAMP,
            is_from_me BOOLEAN, PRIMARY KEY (message_id, chat_jid)
        );
        CREATE TABLE poll_votes (
            poll_message_id TEXT NOT NULL, chat_jid TEXT NOT NULL, voter TEXT NOT NULL,
            selected_hashes TEXT NOT NULL, vote_timestamp_ms INTEGER NOT NULL, vote_message_id TEXT,
            PRIMARY KEY (poll_message_id, chat_jid, voter)
        );
        """
    )
    conn.commit()
    conn.close()
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(db_path))
    names = {"447700900002": "Ana", "447700900003": "Ben", "447700900004": "Cat"}
    monkeypatch.setattr(whatsapp, "get_sender_name", lambda jid: names.get(jid, jid))
    return db_path


def _add_poll(db_path, options, selectable=1, message_id=POLL_ID, chat=CHAT):
    with sqlite3.connect(db_path) as conn:
        conn.execute(
            "INSERT INTO polls VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
            (message_id, chat, "447700900001", "Which day?", json.dumps(options), selectable, "2026-12-02 10:00:00", 1),
        )


def _add_vote(db_path, voter, options, ms, message_id=POLL_ID, chat=CHAT, raw_hashes=None):
    hashes = raw_hashes if raw_hashes is not None else [_h(o) for o in options]
    with sqlite3.connect(db_path) as conn:
        conn.execute(
            "INSERT INTO poll_votes VALUES (?, ?, ?, ?, ?, ?)",
            (message_id, chat, voter, json.dumps(hashes), ms, f"V{ms}"),
        )


def test_create_poll_posts_to_the_bridge(monkeypatch):
    ok = DummyResponse(payload={"success": True, "message": "Poll sent", "message_id": POLL_ID, "chat_jid": CHAT})
    calls = _capture_post(monkeypatch, ok)

    result = mcp_main.create_poll(CHAT, "Which day?", ["Tue", "Wed"], multiple_choice=True)

    assert result["success"] is True
    assert result["message_id"] == POLL_ID
    assert calls[0]["url"].endswith("/poll/create")
    assert calls[0]["json"] == {
        "recipient": CHAT,
        "question": "Which day?",
        "options": ["Tue", "Wed"],
        "multiple_choice": True,
        "dry_run": False,
    }
    assert calls[0]["kwargs"] == {"timeout": whatsapp.CREATE_POLL_TIMEOUT_S}


def test_create_poll_dry_run_is_passed_through(monkeypatch):
    calls = _capture_post(monkeypatch, DummyResponse(payload={"success": True, "dry_run": True}))

    result = mcp_main.create_poll("447700900002", "Q?", ["a", "b"], dry_run=True)

    assert result["dry_run"] is True
    assert calls[0]["json"]["dry_run"] is True
    assert calls[0]["json"]["multiple_choice"] is False


@pytest.mark.parametrize(
    "recipient, question, options",
    [
        ("", "Q?", ["a", "b"]),
        (CHAT, "  ", ["a", "b"]),
        (CHAT, "Q?", ["a"]),
        (CHAT, "Q?", [str(i) for i in range(13)]),
        (CHAT, "Q?", "a,b"),
    ],
)
def test_create_poll_rejects_bad_input_without_calling_the_bridge(monkeypatch, recipient, question, options):
    calls = _capture_post(monkeypatch, DummyResponse(payload={"success": True}))

    result = mcp_main.create_poll(recipient, question, options)

    assert result["success"] is False
    assert calls == []


def test_create_poll_passes_bridge_error_through(monkeypatch):
    _capture_post(
        monkeypatch,
        DummyResponse(status_code=400, payload={"success": False, "message": 'option "a" appears more than once'}),
    )

    result = mcp_main.create_poll(CHAT, "Q?", ["a", "a"])

    assert result == {"success": False, "message": 'option "a" appears more than once'}


def test_poll_results_count_each_voters_latest_selection(poll_db):
    _add_poll(poll_db, ["Tue", "Wed", "Thu"], selectable=0)
    _add_vote(poll_db, "447700900002", ["Wed", "Thu"], 2000)
    _add_vote(poll_db, "447700900003", ["Wed"], 3000)
    _add_vote(poll_db, "447700900004", [], 4000)  # took the vote back

    result = mcp_main.get_poll_results(POLL_ID)

    assert result["success"] is True
    assert result["question"] == "Which day?"
    assert result["multiple_choice"] is True
    assert result["total_voters"] == 2
    assert [(o["option"], o["votes"]) for o in result["options"]] == [("Tue", 0), ("Wed", 2), ("Thu", 1)]
    assert result["options"][1]["voters"] == [
        {"jid": "447700900002", "name": "Ana"},
        {"jid": "447700900003", "name": "Ben"},
    ]
    assert result["chat_jid"] == CHAT
    assert result["created_by_me"] is True
    assert "unmatched_selections" not in result


def test_poll_results_single_choice_and_unknown_option(poll_db):
    _add_poll(poll_db, ["Yes", "No"], selectable=1)
    _add_vote(poll_db, "447700900002", ["Yes"], 1000)
    _add_vote(poll_db, "447700900003", [], 1500, raw_hashes=[_h("Maybe")])  # option added later

    result = mcp_main.get_poll_results(POLL_ID, CHAT)

    assert result["multiple_choice"] is False
    assert [(o["option"], o["votes"]) for o in result["options"]] == [("Yes", 1), ("No", 0)]
    assert result["total_voters"] == 2
    assert result["unmatched_selections"] == 1


def test_poll_results_needs_chat_when_the_id_is_ambiguous(poll_db):
    _add_poll(poll_db, ["a", "b"])
    _add_poll(poll_db, ["a", "b"], chat="447700900002@s.whatsapp.net")

    assert mcp_main.get_poll_results(POLL_ID)["success"] is False
    assert mcp_main.get_poll_results(POLL_ID, CHAT)["success"] is True


def test_poll_results_explains_votes_without_their_poll(poll_db):
    _add_vote(poll_db, "447700900002", ["a"], 1000)

    result = mcp_main.get_poll_results(POLL_ID)

    assert result["success"] is False
    assert "poll itself is not" in result["message"]


def test_poll_results_unknown_poll(poll_db):
    result = mcp_main.get_poll_results("NOPE")

    assert result["success"] is False
    assert "No poll with message ID NOPE" in result["message"]


def test_poll_results_before_the_bridge_has_poll_tables(tmp_path, monkeypatch):
    db_path = tmp_path / "messages.db"
    sqlite3.connect(db_path).close()
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(db_path))

    result = mcp_main.get_poll_results(POLL_ID)

    assert result["success"] is False
    assert "poll support" in result["message"]
