"""Verify continuation through botapi.top with a dedicated user test key."""
import getpass
import http.client
import json
import os
import re
import secrets
import sys
import time


def send(key, session, messages, previous=None):
    request = dict(model="gpt-6.3-astra", input=messages, stream=True, store=False,
                   max_output_tokens=256, prompt_cache_key=session)
    if previous:
        request["previous_response_id"] = previous
    body = json.dumps(request).encode()
    headers = {"Authorization": "Bearer " + key, "Content-Type": "application/json",
               "session-id": session, "Accept": "text/event-stream"}
    conn = http.client.HTTPSConnection("botapi.top", timeout=60)
    started = time.monotonic()
    text = ""
    first = None
    try:
        conn.connect()
        connected = time.monotonic()
        conn.request("POST", "/v1/responses", body, headers)
        written = time.monotonic()
        response = conn.getresponse()
        received = time.monotonic()
        print(f"connect={connected-started:.3f}s write={written-connected:.3f}s",
              f"wait_headers={received-written:.3f}s status={response.status}")
        first_event = None
        if response.status != 200:
            raise RuntimeError(f"HTTP {response.status}")
        for line in response:
            if time.monotonic() - started > 90:
                raise TimeoutError("SSE timeout")
            if not line.startswith(b"data:") or line[5:].strip() == b"[DONE]":
                continue
            first_event = first_event or time.monotonic() - started
            event = json.loads(line[5:])
            kind = event.get("type")
            if kind == "response.output_text.delta" and event.get("delta"):
                first = first or time.monotonic() - started
                text += event["delta"]
            if kind in ("error", "response.failed", "response.incomplete"):
                raise RuntimeError(kind)
            if kind == "response.completed" and first is not None:
                obj = event["response"]
                usage = obj.get("usage") or {}
                print(f"bytes={len(body)} first_sse={first_event:.3f}s first_text={first:.3f}s",
                      f"connected_to_text={first - (connected-started):.3f}s",
                      "input=", usage.get("input_tokens"), "cached=",
                      (usage.get("input_tokens_details") or {}).get("cached_tokens"),
                      "output=", usage.get("output_tokens"))
                return obj.get("id"), text.strip()
        raise RuntimeError("incomplete SSE stream")
    finally:
        conn.close()


def probe(key):
    marker = secrets.token_hex(12)
    session = secrets.token_hex(16)
    start = {"role": "user", "content": f"Remember the code {marker}. Reply only OK."}
    query = {"role": "user", "content": "Return only the code from my first message."}
    previous, reply = send(key, session, [start])
    if not re.fullmatch(r"resp_[a-zA-Z0-9_-]{1,200}", previous or "") or reply != "OK":
        raise RuntimeError("invalid first response or missing response ID")
    try:
        _, answer = send(key, session, [query], previous)
    except RuntimeError as err:
        print("continuation:", err)
        answer = None
    control = [start, {"role": "assistant", "content": reply}, query]
    _, expected = send(key, secrets.token_hex(16), control)
    print("continuation_match=", answer == marker, "control_match=", expected == marker)
    return answer == expected == marker


if __name__ == "__main__":
    key = os.getenv("BOTAPI_TEST_KEY")
    if not key and sys.argv[1:] == ["--prompt"] and sys.stdin.isatty():
        key = getpass.getpass("botapi.top test API key (hidden): ").strip()
    if not key:
        sys.exit("BOTAPI_TEST_KEY unavailable. No requests sent.")
    try:
        sys.exit(0 if probe(key) else 1)
    except (RuntimeError, OSError, http.client.HTTPException, ValueError) as exc:
        sys.exit(str(exc) if isinstance(exc, RuntimeError) else type(exc).__name__)
