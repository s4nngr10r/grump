# Threat model

## Who can spend

grump controls payment authority for one dedicated wallet and one PostgreSQL ledger. Agents, sellers, and facilitators can submit untrusted inputs. grump trusts the operator, gateway, database, private signer, and configured Base RPC provider.

Give each agent its own bearer credential. Keep the signer, wallet key, database, and operator credentials outside the agent's reach. Anyone who can sign through another path can bypass grump's budget. Use the separate operator listener when agents should have no route to operator endpoints. The default Compose setup uses public credentials for the local ledger-only demo. Signer-enabled startup requires private, distinct credentials, a non-administrative database role and a configured Base RPC. Follow the [signing deployment guide](operator-guide.md#enable-signing-with-compose).

## What happens when something goes wrong

**An agent tries to overspend.** grump checks the recipient and limits at every level of the budget hierarchy. Concurrent requests against the same organization reserve against the same ledger. A retry with the same idempotency key and intent gets the original payment ID. Requests for another agent's payments are denied. A compromised agent can still make purchases that its policy allows.

**Signing is interrupted.** grump records the signing attempt before contacting the signer. If the response is lost, the money stays reserved while the outcome is uncertain. A pause blocks new signing through grump. An authorization already in circulation can still execute until it expires or its nonce is used.

**A seller claims it was paid.** grump requires finalized Base evidence before it records spend or releases a hold for which signing was attempted. A reservation still in the pre-signing state can expire against the database clock. An unavailable RPC or missing evidence can leave money reserved. The authorization fixes the recipient, amount, validity window, and nonce. It does not prove delivery or bind the seller URL, so send the signed header only to the intended seller and keep it out of redirects and logs.

## Recovery

The database holds the spending history. Restoring a stale backup can make already-spent funds look available, so recover and reconcile the ledger before resuming signing. Database administrators can edit the audit records. Daily limits reset at UTC midnight, and unresolved holds carry forward.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting when available. Include the commit SHA, impact, and steps to reproduce with an unfunded wallet. Keep credentials and signed authorizations out of the report.
