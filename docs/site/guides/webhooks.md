# Webhooks

This page covers sending the router's events to a chat channel or your own program, and checking that they came from the router. Webhooks are a section of the **Settings** page and take the permission `settings.manage`.

## Add one

1. Enter a name, the address and the format: signed JSON, Slack or Discord.
2. Choose the events and select **Add webhook**.
3. For the JSON format, copy the signing secret. It starts with `whsec_` and is shown once.
4. Send a test. The list of deliveries shows the receiver's answer.

The Slack format sends `{"text": "..."}`, which Mattermost and Google Chat also accept. The Discord format sends `{"content": "..."}`. Neither is signed, so their address is itself a secret.

The router can reach private addresses, including its own machine. It refuses link-local addresses and those of cloud metadata services. In a container, `127.0.0.1` is the container and not the host.

## Events

| Type | When | `data` |
|---|---|---|
| `client.offline` | A client has been gone for a minute | `client` |
| `client.online` | A client connected for the first time, or came back | `client`, `models` |
| `model.unavailable` | No client has served a model for a minute | `model` |
| `model.available` | A model is served for the first time, or again | `model` |
| `model.failing` | At least half of a model's attempts failed in 10 minutes, out of at least 5 | `model`, `attempts`, `failed`, `window_minutes` |
| `model.recovered` | Fewer than a quarter of them fail now | The same |
| `budget.reached` | A key, user or team used up a [budget](costs-and-budgets.md) | `kind`, `name`, `resets_at` |
| `audit` | Anything is added to the audit log. Off unless chosen | `actor`, `action`, `target`, `ip` |
| `test` | Somebody sent a test | Empty |

`client` has the form `owner/name`. The two events about failing models need the [request log](performance.md#the-request-list).

A client that restarts within a minute causes no event.

## The request

A POST with a JSON body:

```json
{
  "id": "evt_0123456789abcdef",
  "type": "client.offline",
  "timestamp": "2026-12-29T13:25:44.534Z",
  "router": "llmesh",
  "text": "Client alice/workstation is offline.",
  "data": {"client": "alice/workstation"}
}
```

`text` is for people, and its wording can change. Programs should use `type` and `data`.

| Header | Content |
|---|---|
| `webhook-id` | The event's `id`, the same for every try |
| `webhook-timestamp` | When this try was sent, in Unix seconds |
| `webhook-signature` | `v1,` and the signature in base64 |

## Check the signature

The scheme is [Standard Webhooks](https://www.standardwebhooks.com/), so its libraries work. The signature is an HMAC-SHA256 of `<id>.<timestamp>.<body>`. Its key is the part of the secret after `whsec_`, decoded from base64. Use the body's bytes as received, before parsing.

A receiver that needs only Python's standard library:

```python title="receiver.py"
import base64
import hashlib
import hmac
import json
import os
import time
from http.server import BaseHTTPRequestHandler, HTTPServer

SECRET = os.environ["LLMESH_WEBHOOK_SECRET"]
TOLERANCE = 300  # seconds


def verified(headers, body):
    msg_id = headers.get("webhook-id", "")
    timestamp = headers.get("webhook-timestamp", "")
    try:
        if abs(time.time() - int(timestamp)) > TOLERANCE:
            return False
    except ValueError:
        return False
    key = base64.b64decode(SECRET.removeprefix("whsec_"))
    signed = f"{msg_id}.{timestamp}.".encode() + body
    expected = base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest())
    return any(
        hmac.compare_digest(expected, part.removeprefix("v1,").encode())
        for part in headers.get("webhook-signature", "").split()
        if part.startswith("v1,")
    )


class Receiver(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        ok = verified(self.headers, body)
        self.send_response(204 if ok else 401)
        self.end_headers()
        if ok:
            event = json.loads(body)
            print(event["id"], event["type"], event["text"], flush=True)


if __name__ == "__main__":
    HTTPServer(("127.0.0.1", 8099), Receiver).serve_forever()
```

Run it with the secret, and send a test from the portal:

```bash
LLMESH_WEBHOOK_SECRET='whsec_...' python3 receiver.py
```

It prints the event, and the portal shows the answer 204. With a wrong secret the answer is 401. The time limit stops somebody from sending a recorded request again later.

## Failures and retries

A delivery succeeds with any 2xx status within 10 seconds. Everything else is a failure, redirects included. The router tries again after 10 seconds, 1 minute, 5 minutes, 30 minutes and 2 hours, then gives up. A test is tried once. Waiting deliveries survive a restart.

- An event can arrive twice, for example when the answer got lost. Remember the ids you have handled.
- Events can arrive out of order. Compare `timestamp`.
- Answer first and do slow work afterwards.

**Pause** stops a webhook, and events during that time are not sent later. **New signing secret** replaces the old one at once, so deliveries fail until the receiver has the new one. The retries cover a short gap.

A router can have 50 webhooks with 1,000 waiting deliveries each. Above that, new events for that webhook are dropped.

A router that is down sends nothing. Watch its `/health` address from another machine as well.
