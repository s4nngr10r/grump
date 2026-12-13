# Operator and API guide

Start with the [local walkthrough](../README.md#quickstart). This guide covers policy settings, the payment API, and the external services needed for signing and settlement.

## Policy and ledger

Start with [`policy.example.yaml`](../policy.example.yaml). Each agent belongs to a workflow, each workflow to a project, and each project to an organization. Every level can set a tighter limit. A payment must pass all four sets of rules.

| Setting | Meaning |
| --- | --- |
| `budget` | Maximum combined settled spend in the selected period and open reservations. |
| `budget_period` | `cumulative` (default) or `daily` (UTC midnight to midnight). |
| `max_payment` | Maximum size of one payment. |
| `pending` | Maximum amount set aside for payments with unresolved outcomes. |
| `per_minute` | Maximum new reservations in a rolling 60-second window. |
| `recipients` | Wallet addresses this scope can pay. |
| `merchants` | Optional additional rules matching an exact HTTPS hostname, recipient, and maximum amount. |
| `reference`, `deviation_bps` | Optional target price and allowed deviation in basis points. For example, `1000` means 10%. |

Amounts are written in millionths of USDC. A `max_payment` of `100000` allows payments of up to 0.10 USDC. Reference prices are fixed per scope, so use them when a scope covers purchases with similar prices.

Daily budgets count settled transfers by the UTC date of their finalized Base block. Pending holds carry across midnight until settlement or expiry. Cumulative scopes count all settled transfers.

### Initialize or change policy

Start with an empty PostgreSQL database and your YAML policy. grump creates the schema and stores the policy on first startup. Later starts reuse the ledger and its saved limits. Keep the payer and scope hierarchy in the YAML in sync with the ledger.

To change limits, fetch `GET /v1/policy`, edit the `policy` object, and send it back with its `version` to `PUT /v1/policy`. The response gives the new version. A concurrent edit returns HTTP 409. Use the JSON field names from GET (for example, `MaxPayment` and `PerMinute`). The bootstrap YAML uses `max_payment` and `per_minute`.

New ledgers and policy updates support up to 4 MiB of compact policy JSON. PUT allows additional space for the version envelope. Use compact JSON for large requests. Oversized requests return HTTP 413. Existing policies above 4 MiB can still be fetched, resubmitted, and edited within their current size.

Updates preserve the payer, hierarchy, and existing holds. Lowering a limit below current exposure blocks new reservations. A policy change blocks signing and replay of earlier reservations. Their holds stay active until settlement or expiry.

### Merchant rules

```yaml
merchants:
  - domain: seller.example
    recipient: "0x2222222222222222222222222222222222222222"
    max_payment: 100000
```

The recipient must also appear in the scope's `recipients` list. Rules match the exact hostname on the default HTTPS port. Apply rules at each scope that needs a tighter merchant restriction. A domain rule checks the quoted URL and cannot prove that the merchant controls the wallet or delivers the service.

### Rolling counter retention

The gateway prunes expired one-minute counters in batches of up to 4,096 rows, including in ledger-only mode. Payment and audit records have separate tables. On a large existing ledger, build the cleanup index before restarting the gateway to avoid delaying startup.

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS grump_velocity_second ON grump_velocity(second);
```

### Reservations and state

Requests within one organization serialize across gateway instances. Different organizations can reserve concurrently. A batch commits its decisions, exposure, rolling counters, and audit events together. Policy and lifecycle changes take a ledger-wide lock. Audit reads wait for in-flight writes before advancing the cursor.

Available funds subtract settled spend and open holds. A pause persists and blocks new reservations and signing claims. Already issued signatures remain usable within their signed limits.

| State | Meaning |
| --- | --- |
| `requested` | Audit event recorded with the decision. |
| `rejected` | Persistent denial with a machine-readable reason. |
| `reserved` | Holds exposure at every applicable scope. |
| `unknown` | Holds exposure, including after a signer crash or uncertain settlement. |
| `signed` | Holds exposure and persists a single authorization for idempotent replay while available. |
| `settled` | Records spend and removes the hold after finalized chain evidence. |
| `expired` | Releases a never-signed reservation after its deadline, or a signing attempt after finalized nonce evidence proves it can no longer execute. |

The gateway checks for expired, unclaimed reservations at startup and once a minute while running, even without RPC. It records `unsigned_expired` and restores the reserved amount at every scope. If signing has started, the hold requires finalized chain evidence.

Use one stable `Idempotency-Key` per purchase and agent. A different intent under the same key returns HTTP 409. A rejected request keeps its original outcome. A fresh key starts a separate purchase and can create an additional charge.

## REST and x402 flow

Agent routes require the agent's bearer token. Operator routes require `GRUMP_OPERATOR`. An agent's identity comes from its credential.

| Agent request | Purpose |
| --- | --- |
| `POST /v1/payments` | `Idempotency-Key` header and JSON `{"payment_required":"<base64 header>","choice":0}`. Policy denial returns 422 with the persisted decision. |
| `GET /v1/payments/{id}` | Current state for the owning agent. |
| `POST /v1/payments/{id}/sign` | Requires an empty request body and returns the x402 `PAYMENT-SIGNATURE` header. Any body content returns HTTP 400. |
| `POST /v1/payments/{id}/reconcile` | JSON `{"transaction":"0x…"}` with a candidate transaction, or `{}` to check expiry. |

Operator endpoints

| Operator request | Purpose |
| --- | --- |
| `PUT /v1/circuit-breaker` | Operator JSON `{"paused":true}` or `{"paused":false}`. |
| `GET /v1/audit?after=0` | Operator cursor over audit events, up to 100 per response. |
| `GET /v1/exposure?scope=demo` | Operator view of budget, settled, reserved, and available USDC at one scope. CLI equivalent is `grump exposure demo`. |
| `GET /v1/policy` | Current policy and version. |
| `PUT /v1/policy` | Replace policy limits using the version from the last GET. |

`GET /health` checks database connectivity.

To pay, send the seller's `PAYMENT-REQUIRED` header from HTTP 402 to grump. Reserve and sign the offer, then retry the seller request with `PAYMENT-SIGNATURE`. Submit the transaction hash from `PAYMENT-RESPONSE` for reconciliation. The client handles merchant requests and should protect the signed header as executable payment material.

The current adapter supports x402 V2 `exact` with native Base USDC and EIP-3009. Authorization windows range from 1 to 300 seconds. [x402 V2 specification](https://github.com/x402-foundation/x402/blob/main/specs/x402-specification-v2.md) · [Exact EVM scheme](https://github.com/x402-foundation/x402/blob/main/specs/schemes/exact/scheme_exact_evm.md)

### External signer and RPC

Set `GRUMP_SIGNER_URL` and `GRUMP_SIGNER_TOKEN` to connect a trusted HTTP signer. It receives a POST with `primaryType: "TransferWithAuthorization"`, the EIP-712 domain (`USD Coin`, version `2`, chain ID `8453`, native Base USDC contract), and the EIP-3009 fields in `message`. It returns `{"signature":"0x<65-byte r,s,v>"}` with `v` equal to 27 or 28. grump verifies the signer address and message before returning the signature.

Set `GRUMP_RPC_URL` to a trusted Base RPC that supports finalized blocks, EIP-1898 block-hash calls, and historical `eth_getLogs`. This starts the reconciliation worker. A supplied transaction hash lets grump check the finalized receipt sooner.

For a payment that reached the signing stage, the worker can release the hold after the authorization window closes if a finalized block proves the nonce was unused. For a used nonce, it searches the validity window and verifies a matching finalized receipt. RPC failures and missing evidence keep the hold in place. [Threat model](threat-model.md) · [USDC authorization contract](https://github.com/circlefin/stablecoin-evm/blob/master/contracts/v2/EIP3009.sol)

### Reference signer

Run `go build -o grump-signer ./cmd/grump-signer` to build the standalone signer. It listens on `127.0.0.1:8090` by default and exposes `POST /sign`. Run it beside a native gateway, or expose it through a private HTTPS proxy accessible to the gateway. Set the same `GRUMP_SIGNER_TOKEN` in both processes and set the gateway URL to `http://127.0.0.1:8090/sign` when they share a host.

Set `GRUMP_DEV_SIGNER_KEY` to an unfunded development wallet’s 32-byte hex key. Run `./grump-signer payer` to print the public address without starting the signer. Set that address as the policy payer before creating the development ledger.

## Run without Compose

Build with Go 1.26.12 or a newer patched release and copy [`policy.example.yaml`](../policy.example.yaml) to `policy.yaml`.

```sh
go build -o grump ./cmd/grump
```

| Variable | Purpose |
| --- | --- |
| `DATABASE_URL` | Your PostgreSQL connection URL. |
| `GRUMP_AGENTS` | A JSON object mapping agent names in the policy to distinct bearer credentials. |
| `GRUMP_OPERATOR` | A separate bearer credential for audit, exposure, policy updates, and pause. |
| `GRUMP_LISTEN` | The API listen address. Defaults to `127.0.0.1:8080`. |
| `GRUMP_OPERATOR_LISTEN` | Optional separate operator listener. It must bind to a loopback IP. When set, the agent listener exposes only agent routes and health. |

Start the service with `./grump serve policy.yaml`. Use random credentials and keep the API on loopback or behind HTTPS. The CLI uses `GRUMP_URL` to find the API and `GRUMP_TOKEN` or `GRUMP_OPERATOR` for authentication. Run `./grump help` to see the commands.

### Enable signing with Compose

For a new wallet and ledger, use both Compose files. Configure a private signer, a trusted Base RPC and a policy matching the signer's payer. Set `GRUMP_DB_ADMIN_PASSWORD`, `GRUMP_DB_APP_PASSWORD`, `GRUMP_DEMO_TOKEN`, `GRUMP_OPERATOR` and `GRUMP_SIGNER_TOKEN` to separately generated random secrets. The Compose agent token must be JSON-string safe, for example hex. Set `GRUMP_SIGNER_URL`, `GRUMP_RPC_URL` and `GRUMP_POLICY_FILE`, and start the services.

```sh
docker compose -f compose.yaml -f compose.signing.yaml up -d --build --wait
```

On an empty database, the overlay creates the gateway login with permission to create and own ledger objects in the application schema. It has no cluster administration privileges. The gateway rejects administrative PostgreSQL roles, public demo API credentials, reused signer credentials and missing RPC configuration when signing is enabled. Keep the signer reachable only from the gateway.

**Existing ledgers.** Stop all gateway replicas before upgrading. Keep the same database, volume and payer. PostgreSQL init scripts only run on an empty data directory. On an existing demo database, rotate the bootstrap administrator's password in PostgreSQL, provision the private `grump_gateway` login, grant it USAGE and CREATE on the ledger schema, and transfer ownership of the grump tables and functions to it. Identity sequences transfer with their owning table. Changing an environment variable alone does not rotate a stored database password. On first startup the gateway installs the request limits in a transaction. Compare exposure, policy and open payments with their pre-upgrade values before enabling the signer.

### Request limits

An agent can create up to the greater of 30 or its configured `per_minute` new decisions in a one-minute admission window. Accepted and denied requests both count. Previously recorded idempotency keys still return their original result or a conflict. The spending policy's rolling limits still apply to accepted reservations. An HTTP 429 creates no payment or audit event for the throttled reservation. Retry later with the same key.

Manual reconciliation allows 12 checks per agent and 120 across the ledger per one-minute window, with up to four concurrent calls. A fifth slot is dedicated to automatic recovery. Overlapping checks on the same payment and excess manual requests return HTTP 429. Use GET to poll payment state while waiting, then retry reconciliation with the same transaction hash. The quotas and slots are shared across replicas. A crashed caller's slot expires after 90 seconds.
