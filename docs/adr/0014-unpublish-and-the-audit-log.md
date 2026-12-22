# ADR 0014 — Taking an event off sale, and the audit log, live in catalog

- Status: accepted (TicketStudio's F6 slice b, decisions 3, 4, 5 and 7 confirmed by the owner on 2026-12-21; built the same day)
- Date: 2026-12-22 (written at the slice's checkpoint, from what was built)

## Context

Phase 13 gives the platform's admins control over a published event. An admin can send it back to draft with a reason (C22), and every such action must stay on record: who, when, what and why (C24). Two services hold state about an event on sale: catalog owns its status, and inventory owns its seats and holds. Orders and payments keep what was already sold.

Three things can go wrong:

- the status changes but the record of who did it, or the message to inventory, is lost;
- a hold taken while the event is being closed outlives the close;
- a late "published" message reopens an event that was unpublished after it.

## Decision

1. **Catalog runs the action and owns the audit log.** One MongoDB transaction changes the status, appends the audit row (collection `audit`) and writes `catalog.event.unpublished` to the outbox. None of the three exists without the others.
2. **The audit row copies what it names:** the admin's id and email, from the token through the sidecar's `X-User-Id` and `X-User-Email`, and the event's name and business as they were. No route changes or deletes a row.
3. **Inventory closes first, then releases.** The first transaction marks the event off sale. The second releases its open holds and records the message in the inbox. A hold that began before the close reads the event row again, under lock, when it commits, and is refused.
4. **Catalog's time orders messages about one event.** Inventory keeps the time of the last publish or unpublish it applied and ignores an older one, so delivery order does not matter.
5. **Sold seats stay sold, and orders stay valid.** An order carries a snapshot of its event, taken when it was placed, so it can still name an event that no longer has a public page.

## Consequences

- Closing is eventually consistent: a hold can still succeed between catalog's answer and inventory's close. The second transaction releases it. The owner's `make e2e` runs measured 5.9 to 6.6 ms from the answer to the freed seat on the event's socket ([verified facts](../verified-facts.md)).
- The re-read at a hold's end takes `FOR NO KEY UPDATE`. The first version took `FOR UPDATE` and deadlocked with the lock that each hold's foreign key takes; `make e2e` caught it.
- **The log covers events only.** Creating a business (C8) happens in `auth`, which writes no audit row. That is a follow-up in [the plan](../plan.md), because SPEC-admin asks for every admin action.
- An unpublished event may be edited before it is published again, and inventory keeps the seats and prices it already has. Also a follow-up in the plan.

## Amended 2026-12-22: cancelling (C23, slice c)

Cancelling an event uses decisions 1 to 5 as they are, with `catalog.event.cancelled`. Catalog runs both actions through one transaction, and inventory closes the event for either message. Two things are new: a cancelled event is final, so nothing reopens it, and the audit log decides whether a draft was once on sale (it has an `event.unpublished` row) and may therefore be cancelled.

## Alternatives considered

- **An audit service fed by events.** One log for every service, but a row would arrive after the action, and a lost message would lose the record. It becomes worth its cost when several services have admin actions.
- **Catalog calls inventory over gRPC.** The close would be done when the admin gets the answer, but an unpublish would fail whenever inventory is down, and catalog would depend on a service that depends on it.
- **A status of its own, `unpublished`.** It would tell a withdrawn event from a new draft, but every reader of the status would need to learn it, and the business's next step is the same: edit and publish.
