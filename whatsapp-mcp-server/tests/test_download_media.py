"""Tests for download_media: the client timeout and passing the bridge's error through.

Every request goes to a fake ``requests.post``; nothing reaches the bridge or WhatsApp.
"""

import requests

import main as mcp_main
import whatsapp


class DummyResponse:
    def __init__(self, status_code=200, payload=None, text=""):
        self.status_code = status_code
        self._payload = payload
        self.text = text

    def json(self):
        if self._payload is None:
            raise ValueError("not json")
        return self._payload


def _capture_post(monkeypatch, response=None, exc=None):
    calls = []

    def fake_post(url, json, headers=None, **kwargs):
        calls.append({"url": url, "json": json, "kwargs": kwargs})
        if exc is not None:
            raise exc
        return response

    monkeypatch.setattr(whatsapp.requests, "post", fake_post)
    return calls


def test_download_media_waits_longer_than_the_bridge_retry(monkeypatch):
    ok = DummyResponse(payload={"success": True, "message": "ok", "path": "/store/a.ogg"})
    calls = _capture_post(monkeypatch, ok)

    result = whatsapp.download_media("MSG", "447700900002@s.whatsapp.net")

    assert result["success"] is True
    assert result["path"] == "/store/a.ogg"
    assert calls[0]["url"].endswith("/download")
    assert calls[0]["json"] == {"message_id": "MSG", "chat_jid": "447700900002@s.whatsapp.net"}
    # The bridge waits up to 60s for the phone; the client must outlast it.
    assert calls[0]["kwargs"] == {"timeout": 75}


def test_download_media_tool_passes_bridge_error_through_unchanged(monkeypatch):
    bridge_message = "Failed to download media: retry requested, phone has not answered; is it online?"
    _capture_post(monkeypatch, DummyResponse(status_code=500, payload={"success": False, "message": bridge_message}))

    result = mcp_main.download_media("MSG", "447700900002@s.whatsapp.net")

    assert result == {"success": False, "message": bridge_message}


def test_download_media_tool_returns_file_path(monkeypatch):
    ok = DummyResponse(payload={"success": True, "message": "Successfully downloaded audio media", "path": "/p.ogg"})
    _capture_post(monkeypatch, ok)

    result = mcp_main.download_media("MSG", "447700900002@s.whatsapp.net")

    assert result == {"success": True, "message": "Media downloaded successfully", "file_path": "/p.ogg"}


def test_download_media_reports_non_json_errors_and_timeouts(monkeypatch):
    _capture_post(monkeypatch, DummyResponse(status_code=503, payload=None, text="Not connected"))
    result = whatsapp.download_media("MSG", "c@s.whatsapp.net")
    assert result["success"] is False
    assert "HTTP 503" in result["message"] and "Not connected" in result["message"]

    _capture_post(monkeypatch, exc=requests.Timeout("read timed out"))
    result = whatsapp.download_media("MSG", "c@s.whatsapp.net")
    assert result["success"] is False
    assert "read timed out" in result["message"]


def test_download_media_success_without_path_is_a_failure(monkeypatch):
    _capture_post(monkeypatch, DummyResponse(payload={"success": True, "message": "odd"}))

    result = mcp_main.download_media("MSG", "c@s.whatsapp.net")

    assert result["success"] is False
