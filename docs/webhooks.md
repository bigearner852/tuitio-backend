# Webhook signing protocol

Tuitio signs every outgoing webhook callback with HMAC-SHA256 so a receiver can
verify that a request came from Tuitio and that its body was not changed in
transit. The same scheme can be used by third-party services that send signed
callbacks to Tuitio; the verification middleware is implemented in
`internal/webhook`.

## Headers

Each signed request carries two headers:

| Header | Example | Meaning |
|---|---|---|
| `X-Tuitio-Timestamp` | `1700000000` | Unix time in seconds when the request was signed. |
| `X-Tuitio-Signature` | `v1=3f1c...,v1=9ab2...` | Comma-separated `v1=<hex>` HMAC-SHA256 signatures. There is one signature per active secret. |

Signatures are lowercase hexadecimal. The `v1` prefix identifies the signature
scheme so a future algorithm can be added without breaking existing receivers.

## Canonical message

The signed bytes are the timestamp, a single dot, and the raw request body:

```
<timestamp>.<raw body bytes>
```

The signature is:

```
hex( HMAC-SHA256( key = shared_secret, message = "<timestamp>.<raw body bytes>" ) )
```

Use the exact bytes received on the wire. Do not parse and re-serialize JSON
before verifying, because even whitespace or key-order changes alter the
digest.

## Verification steps

1. Read `X-Tuitio-Timestamp` and `X-Tuitio-Signature`. Reject the request if
   either is missing or malformed.
2. Reject the request if the timestamp is more than 5 minutes away from the
   receiver's clock (the default tolerance). This bounds replay of an old
   signed request.
3. Read the raw request body.
4. For every `v1=<hex>` entry in `X-Tuitio-Signature`, compute the expected
   HMAC-SHA256 using the shared secret and compare with a constant-time
   comparison (`hmac.Equal` in Go, `crypto.timingSafeEqual` in Node.js).
5. Accept the request if any signature matches any active secret. Reject with
   `401 Unauthorized` otherwise. A rejected request in Tuitio returns
   `{"error":"invalid signature"}`, `{"error":"missing signature"}` or
   `{"error":"invalid timestamp"}`.

### Example (Go)

```go
ring, err := webhook.NewSecretRing(os.Getenv("WEBHOOK_SIGNING_SECRET"),
    os.Getenv("WEBHOOK_SIGNING_SECRET_PREVIOUS"))
if err != nil {
    log.Fatal(err)
}
verifier := webhook.NewVerifier(ring, webhook.DefaultTolerance)
http.Handle("/webhooks/callback", verifier.Middleware(http.HandlerFunc(handleCallback)))
```

### Example (Node.js)

```js
const crypto = require("crypto");

function verify(secret, timestamp, header, rawBody, toleranceSeconds = 300) {
  const now = Math.floor(Date.now() / 1000);
  if (Math.abs(now - Number(timestamp)) > toleranceSeconds) return false;
  const expected = crypto
    .createHmac("sha256", secret)
    .update(`${timestamp}.`)
    .update(rawBody)
    .digest("hex");
  return header.split(",").some((part) => {
    const [version, digest] = part.trim().split("=");
    if (version !== "v1" || !digest) return false;
    const a = Buffer.from(expected, "hex");
    const b = Buffer.from(digest.toLowerCase(), "hex");
    return a.length === b.length && crypto.timingSafeEqual(a, b);
  });
}
```

## Secret rotation

Two secrets can be active at once so a secret can be rotated without dropping
callbacks:

- The **current** secret signs new outgoing payloads and is always emitted in
  `X-Tuitio-Signature`.
- The **previous** secret remains accepted during the overlap window. When it
  is configured, the signer also emits a second `v1=` signature made with it,
  so receivers that have not yet switched to the new secret still verify.

Rotation procedure:

1. Generate a new random secret (at least 32 bytes, hex or base64 encoded).
2. Set the new value as the current secret and move the old value into the
   previous-secret setting. Both secrets are now active: Tuitio emits both
   signatures and accepts either on incoming callbacks.
3. Update receivers to verify with the new secret.
4. After every receiver uses the new secret and at least one full retry window
   has passed, clear the previous secret. The old secret is then rejected.

With the Go ring this is:

```go
ring, _ := webhook.NewSecretRing(current, previous) // two active secrets
// Later, during rotation:
ring.Rotate(newSecret) // previous becomes the old current; oldest is dropped
```

`SecretRing` is safe for concurrent use: `Rotate` updates the pair atomically
and `Signer`/`Verifier` take a snapshot of the active secrets per request.

## Outgoing requests

```go
signer := webhook.NewSigner(ring)
req, _ := http.NewRequest(http.MethodPost, callbackURL, bytes.NewReader(payload))
signer.SignRequest(req, payload)
resp, err := http.DefaultClient.Do(req)
```

`SignHeaders(payload)` returns the same two headers as an `http.Header` for
callers that build requests another way.

## Replay and body handling

- Verification rejects timestamps outside the tolerance window. Receivers
  should also deduplicate by event id if their endpoint is not idempotent.
- The verification middleware restores the request body after reading it, so
  downstream handlers can decode the payload normally.
- Bodies larger than 1 MiB are rejected with `413 Request Entity Too Large`
  before signature verification.
- The `null` origin and unrelated CORS settings do not affect webhook
  verification; it is independent middleware.
