# grump.

<img src="docs/grump-variant-b.png" alt="grump logo" width="120">

**Give your agents a budget, not a private key.**

grump is a self-hosted payment gateway for AI agents. An agent can buy access to an API or a dataset using a scoped credential while a private signer holds the wallet key. grump checks who the agent can pay and how much it can spend before it requests a signature.

A prompt that says “stay under $5” can’t enforce a shared spending limit. If two agents each request $4 against the same $5 budget, grump reserves the funds for one and rejects the other. The limit holds when grump is the only way those agents can pay from the dedicated wallet.

This proof of concept supports x402 V2 exact payments in USDC on Base. The quickstart runs locally and needs no wallet or RPC credentials.

## Quickstart

From the repository root, start grump and PostgreSQL with Docker Compose.

```sh
docker compose up -d --build --wait
curl --retry 10 --retry-connrefused --retry-delay 1 -fsS http://127.0.0.1:8080/health
```

Check the demo agent's available budget.

```sh
docker compose exec -T grump grump exposure demo
```

On a fresh ledger, `available` is `2000000` (2 USDC) and `reserved` is zero.

Use `docker compose down` to stop grump and keep the ledger. If startup fails, check `docker compose logs grump db`.

## Configure a budget

Compose loads [`policy.example.yaml`](policy.example.yaml). It shows the full hierarchy from organization to project to workflow to agent. Each level can set a total budget, a per-payment cap, a pending limit, a request rate, and allowed recipients. Amounts use millionths of USDC.

To try a different policy, stop the demo, copy the example to `policy.yaml`, edit it, and start a fresh Compose project.

```sh
docker compose down
cp policy.example.yaml policy.yaml
# Edit policy.yaml before starting.
GRUMP_POLICY_FILE=./policy.yaml docker compose -p grump-custom up -d --build --wait
```

Keep the `demo` agent name for this walkthrough. To configure different agents, see [Run without Compose](docs/operator-guide.md#run-without-compose). grump saves its policy in PostgreSQL at first boot. To change limits on an existing ledger, use the [policy API](docs/operator-guide.md#initialize-or-change-policy).

## How a payment works

The agent sends the seller’s x402 quote to grump. grump applies the policy and reserves the amount in PostgreSQL. A private signer authorizes the reserved amount for the specified recipient. The agent retries the seller request with that authorization, and grump checks finalized Base evidence before it settles the payment or releases a hold after signing was attempted. Unclaimed reservations expire locally, including in the quickstart.

See the [operator and API guide](docs/operator-guide.md) for the signer-enabled Compose overlay, Base RPC settings and native startup. The [threat model](docs/threat-model.md) explains what the wallet and deployment must enforce.

## Development

Use Go 1.26.12 or a newer patched release. Set `GRUMP_TEST_DSN` to a disposable PostgreSQL database where your test user can create schemas.

```sh
go test -race ./...
go test -count=1 -v ./internal/httpapi -run '^TestIntegrationHTTP$'
```

The integration test follows an x402 quote through reservation, signing, and simulated Base settlement. GitHub Actions runs `go vet` and the race suite with PostgreSQL 17 on pull requests and pushes to main. Local runs skip database-backed tests when `GRUMP_TEST_DSN` is unset.

[MIT License](LICENSE)
