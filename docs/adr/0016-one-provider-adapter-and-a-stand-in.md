# ADR 0016 — One adapter for the payment provider, and a local stand-in for its server

- Status: accepted (TicketStudio's F7 spec and slice a, decisions confirmed by the owner on 2026-12-23)
- Date: 2026-12-23

## Context

Phase 17 moves the payment to a real provider's hosted page: Stripe, in test mode only. The buyer leaves checkout, pays on the provider's site and comes back, and a signed webhook says what happened.

Three facts make that hard to test against Stripe itself:

- Its hosted page blocks automated tests, so no e2e can press Pay there.
- CI and a new laptop would need keys. Keys belong to the owner and are never in the repo.
- Webhooks come from the internet, and a local stack has no public address.

Until now `payments` decided the result itself, from the `paymentToken` the client sent. A second, simulated adapter beside the real one would leave the real one untested in CI.

## Decision

**`payments` gets one adapter that speaks Stripe's API, and `psp-sandbox` answers it on a laptop and in CI.** Only the address and the keys change between the two.

- **It imitates six calls and nothing else:** create, read and expire a Checkout Session, refund a payment in full, read that refund, and list a payment's last one (the last two since slice (c)). The shapes and error codes were read on docs.stripe.com on 2026-12-23. A parameter it does not know is refused, so an adapter that starts to send something new fails in CI until the stand-in learns it.
- **It keeps the rules the saga leans on:** an idempotency key returns the first answer, and is refused with other parameters; only an open session can be paid or expired; a second refund is `charge_already_refunded`; a total under 0.50 is `amount_too_small`; a session cannot be asked to end in less than 30 minutes, so ending it with the 10-minute hold is `payments`' job.
- **Its page asks how the payment goes, not for a card:** Approve, Refuse, Ask my bank, Leave, in English and Spanish. TicketStudio's mock serves the same page with the same words, so one e2e suite drives both.
- **Its webhooks are signed as Stripe's are** (HMAC-SHA256 of `timestamp.body`, in `Stripe-Signature`) and sent again, with the same body and a new signature, until the answer is 2xx: after 1, 2, 5, 15 and 30 s. Stripe's sandbox waits hours; seconds let a test see a retry.
- **It can lose a webhook on request** (task b2): the action `approve_silently` pays and sends nothing. No button shows it, only a test can send it.
- **A refund can wait or fail on request** (task c1): paid with `approve_refund_waits`, a payment's refund answers `pending` and succeeds 3 s later; with `approve_refund_fails` it answers `succeeded` and fails 3 s later, as Stripe's test cards 4000 0000 0000 7726 and 4000 0000 0000 5126 do. Each step sends its webhook (`refund.created`, then `refund.updated` or `refund.failed`). After a failure the same idempotency key still repeats the first answer, and another key makes a new refund that works, which is what the owner does from the provider's dashboard.
- **A refused card is told** (task c1): Refuse sends `payment_intent.payment_failed` and leaves the page open. The webhook carries the payment's own metadata, not the session's, as at Stripe.
- **It is small:** Go, the standard library only, no database. A restart forgets every payment.
- **It never leaves local and CI.** Compose publishes it on `127.0.0.1:8090`, because the buyer's browser opens its page. It has no Terraform, and it does not start with a key that is not `sk_test_…`.

## Alternatives

- **`stripe-mock`,** Stripe's own test server. It checks requests against the API's schema but keeps no state, has no payment page and sends no webhooks.
- **Stripe's sandbox in CI.** It needs a secret in CI, a tunnel for the webhooks and a page that refuses robots. The owner's manual run in slice (d) covers it instead.
- **Two adapters, a simulated one and the real one.** Less to build, but CI would never run the code that talks to Stripe.
- **Serving the page from `payments`.** One image fewer, but test-only code would ship in the service that handles money.

## Consequences

- A tenth image to build and scan.
- The stand-in can be wrong about Stripe. Slice (d) records real webhooks as fixtures and compares them with what it sends; until then, "works with Stripe" is not claimed.
- **Refunded means the provider says so** (task c2). Until then `payments` took a refund the provider held as `pending` for a finished one. Now the payment is written as `refunding` before the call, and only the provider's word moves it: its answer, a webhook, or the check, which asks after 60 s and then hourly. A refund only moves forward, waiting to done to failed, so news twice or out of order ends the same. `charge_already_refunded` is no longer taken for done: the refund it speaks of is read.
- **A failed refund is a person's to make again,** at the provider, because the same key repeats the same failure for a day. Its webhooks carry a refund id we have never seen, so a refund is matched by the provider's payment and not by its own id, and a new one is taken only after the last one failed. Known limits: if the webhook of a refund that fails after it succeeded is lost, nobody here finds out, because finished refunds are not asked about; and a refund for part of a payment is refused with a 500, so it must be made in full.
- **An admin sees both, in Problems** (task c3). `payments.payment.refund_failed` lists the refund at once, without the 10 minutes a slow one gets, until `payments.payment.refunded` comes after it. `payments.payment.attempt_refused` is counted by message, as a buyer may be refused many times on one page; it says `declined` and never the provider's code. The refusal's webhook does not name our session, so our payment id travels in the payment intent's metadata; a refusal without it is not ours and gets a 200.
- **`payments` writes before it calls** (task a3): the payment is stored as `pending`, then the session is opened with the payment's id as the idempotency key, then its reference and the link's message are stored together. A crash at any point ends in the same session, and a webhook always finds its payment, even one that beats our last write.
- **The webhook believes nothing early:** the signature over the raw body and its age come before any parsing and before the database. An event that fits no payment, or has another session, amount or currency, is a 500, so the provider sends it again and the log shows it. A live event is refused.
- **The session outlives the hold by 31 minutes,** the shortest the provider allows plus one for clocks. So `payments` closes it when the order expires (slice (b), task b1), and asks the provider instead of trusting its own clock: a session that will not close because it was paid is settled as its webhook would settle it, and the saga's `hold_lapsed` refund returns the money. If the provider cannot be reached the message is retried and then dead-lettered, and the page closes by itself at the end of the 31 minutes.
- **A cancelled event closes its pages the same way** (task c4): `orders` ends its waiting orders as `expired`, so `payments` needs no message of its own for it. A payment that beat the close is refunded with the cancel as its cause.
- **A webhook can be lost, so `payments` also asks** (task b2). The provider gives up after some tries, and we may be down for all of them. A payment that has waited over 60 s on the page is asked about until it ends. The webhook stays the normal way: `payments_settled_total` says who found each payment, and a growing share of `check` means webhooks are not arriving.
- **A session the provider does not know ends its payment as `expired`,** with an error in the log (the owner's decision, 2026-12-23). `psp-sandbox` forgets on every restart, and without an end we would ask for ever. Anywhere else it means the key of another account: money that still arrives by webhook counts and is refunded, but someone has to look. Only the provider's own `resource_missing` counts as this answer; any other 404 changes nothing.
- **The link is a secret with one reader** (task a4): whoever holds it can pay. Only `payments`' outbox, the message and the order carry it. `orders` shows it to the order's buyer while it can be paid, the list only says `payable`, and neither service's database errors print their values. With `psp-sandbox` a session's id is enough to build the link, so `payments` keeps ids out of its errors and silences the HTTP client's own log of URLs (b1).
- **One Stripe sandbox per environment.** An endpoint gets every event of its sandbox, and one about a payment we do not have is a 500, so two environments sharing a sandbox would refuse each other's events.
- **The webhook is `payments`' only public route.** It comes through the gateway and a sidecar whose policy names that path alone; it has its own budget at the gateway, 50 a second and bursts of 100 per IP (task b3), because the provider sends many payments from few addresses and buyers' writes must not use it up. A webhook refused with 429 is sent again, and the check finds it if it is not. `payments` reads at most 256 KB of a body.
