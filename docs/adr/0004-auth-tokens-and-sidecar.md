# ADR 0004 — Access tokens (in-house RS256 JWT) and the auth sidecar

- Status: accepted
- Date: 2026-11-29

## Context

Every service must authorize requests without trusting the network, and the project is meant to show how each piece works. The two options were a general JWT library or a narrow implementation that only does what ticketmesh needs.

## Decision

**Tokens.** `identity/internal/token` signs and verifies JWTs with **RS256 only**.
- **Algorithm:** the verifier requires `alg == "RS256"` before it looks up a key or checks the signature. The header confirms the algorithm; it never chooses it.
  - This closes `alg=none`.
  - It also closes algorithm confusion: a token "signed" with HS256 using the RSA public key as the HMAC secret.
- **Order of checks:** algorithm, key (`kid`), signature, and only then the claims. A claim is never read from an unverified token.
- **Claims:** `iss`, `aud`, `exp` and `nbf` are checked, with 30 s of leeway for clock skew. `sub` and `exp` are required.
- **Keys:**
  - minimum 2048-bit RSA (keygen makes 3072);
  - the `kid` is the RFC 7638 thumbprint, so it is derived from the key and needs no registry.

**Keys and rotation.**
- **Storage:** private keys are PKCS#8 PEM files in a directory: a Docker volume locally, Secret Manager versions on GCP. They are never in the repo.
- **Rotation:** the newest file signs, and every file verifies and is published in JWKS. To rotate, add a file (`make rotate-keys`). Delete the old file only after the longest token TTL (15 min) has passed.

**Passwords.**
- argon2id at the OWASP minimum: 19 MiB of memory, 2 iterations, 1 thread.
- PHC string format, so the cost can be raised later without breaking old hashes.
- An unknown user costs the same as a wrong password (dummy verify), and both get the same response.

**Sidecar.** One sidecar sits in front of each service and shares its network namespace. The service binds to loopback, so the sidecar is its only way in. For each request the sidecar:
1. deletes any `X-User-*` headers the caller sent;
2. applies a **default-deny** route policy: `METHOD /prefix=public|authenticated|role:<name>`;
3. verifies the token against a cached JWKS and checks the role;
4. sets `X-User-Id` and `X-User-Roles`, and drops the `Authorization` header before forwarding.

JWKS refresh:
- runs every 5 min, and also when a token names an unknown `kid` (a fresh rotation);
- the on-demand refresh is limited to once per 30 s, so random `kid`s cannot turn sidecars into an amplifier against auth.

**Gateway.** It does not authorize. It forwards the token, and authorization happens at the service boundary. That way a request reaching a service from anywhere other than the gateway is still checked.

## Not done (yet)

- **Refresh tokens:** access tokens last 15 min and clients log in again.
- **Revocation before expiry:** there is no deny-list, so a leaked token is valid until `exp`. Mitigated by the short TTL.
- **Full OIDC:** there is no `/authorize` or browser flow. The discovery document lists only the endpoints that exist.
- **Login rate limiting:** comes with the gateway rate limiter in phase 8.
- **mTLS between gateway and sidecar:** the trust boundary today is the token plus the private network.

## Consequences

- The code is small enough to read in one sitting and is tested against the known attacks: `alg=none`, HS256 confusion, tampered payload, a foreign key claiming our `kid`, and spoofed identity headers.
- We own the security of this code. Any change to `internal/token` needs its adversarial test cases kept green.
