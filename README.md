# Merkle executor

A Go daemon and independently versioned SDK for executing curator-committed
RecipeExecutor programs. Recipes own protocol calls, financial policy,
permissions, gates and postconditions. Isolated claim providers fill authorized
arguments. The runtime supplies authorized inputs,
simulates the exact transaction, submits it and tracks external settlement.

All runtime state is held in RAM. There are no journals, databases, state
folders or restart recovery. Run one active owner per signing account. Restart
loses pending transaction and order tracking; old transactions and orders may
still execute. Drain work before upgrading or restarting.

## Run

Use Go 1.27.5 and copy [the example configuration](config/example.yaml).

```sh
make build
bin/merkle-executor check-config --config config/example.yaml
bin/merkle-executor plan --config config/example.yaml
bin/merkle-executor run --config config/example.yaml
```

Simulation is the default and needs no key. Send mode requires a finite positive
`txManager.maxFeeGwei` and a private key supplied through `signer.keyEnv` (default
`MERKLE_EXECUTOR_PRIVATE_KEY`). YAML contains environment variable names, never
secret values. Set `chain.rpcUrl` to an HTTP(S) endpoint on the configured
chain. Set referenced environment variables to nonempty values. Executor accounts are
validated at startup. `signer.address` defaults to the caller that the listed
executors share; set it to the keeper EOA when a caller is an AccessManager, when
callers differ, or with `discovery`. The signing key must match this
address, and forwarding requires an immediate grant for the selected function.

`discovery` finds executors on the chain, beside or instead of the listed ones.
It names three contracts: the executors' `factory`, the strategies' factory
(`adapters`) and the `registry` that approves strategies. Every `interval` (one
minute) the service reads them again, so that a new executor needs no restart. One
runs when all of these hold: the factory made it, its account belongs to an
approved strategy, the account lets it make each of its calls, every call is in
the accepted list, and its caller is the signer or an AccessManager that admits the
signer at once. The log names what is missing. The signer pays the gas of every
executor that meets them.

A listed executor that is switched off (without a caller) stays idle, and starts
within the same interval once it is switched on.

`strategies` is an ordered list of executor addresses. Accounts come from the
contracts, and active permission artifacts come from `curator.url`. Duplicate
executors and unknown YAML fields are rejected. `plan` discovers, assembles and
simulates without signing or publishing orders. Partial candidate failures are
logged to stderr in strategy order while healthy calldata remains on stdout.
`run` continuously drives transaction and external settlement work until stopped;
stopping discards RAM tracking when the process exits.

In send mode each executor waits one minute after successful settlement before
it can run again. To change this cooldown for individual executors, map their
quoted addresses from `strategies` to positive Go durations such as `6h` in
`strategyIntervals`. Idle checks do not start a cooldown. Restarting the process
clears all cooldowns.

`strategyMinimums` maps the addresses of Rebalance and Allocate idle executors to
the smallest move worth a transaction, in base units of the moved asset
(`1000000` is 1 USDC). The executor stays idle while every deposit and withdrawal
it would make is smaller. Once one reaches the minimum, the whole recipe runs,
smaller moves included. Leave it unset for other recipes, whose gates may not be
amounts.

Set `txManager.targetBaseFeeGwei` and `txManager.maxFeeWait` together to save gas.
Ready work then waits, reported as idle, until the latest base fee is at or below
the target. After the maximum wait it is sent at the current price. The wait applies
to every executor and restarts with the process, so leave it unset for urgent work.
Each send starts with a low recent tip, at least 0.001 gwei; replacements raise it
every 30 seconds until it is included.

When configured, `/healthz`, `/readyz` and `/metrics` expose process health and
keeper outcomes. Readiness reflects the latest iteration; an executor that fails
on its own doesn't change it. After five failures in a row, while others work, it
is tried again after one minute, then two, up to an hour.

In send mode `/status` lists the automations that this service runs, and those that
were let in but lack something: `approval` (a call isn't accepted any more) or
`admission` (the AccessManager doesn't admit the signer). `failing` means that at
least the last five tries failed. `sent` is the last transaction that went through
since the process started. It answers with public facts only, without credentials;
keep the port inside the cluster all the same. `version` prints build
metadata. There are no offline checkpoint commands.

RPC failures include the method and, for contract calls, target, four-byte
selector and block. Diagnostics retain HTTP status, JSON-RPC code and fixed
failure classifications; URLs, credentials, headers, full calldata, provider
messages and error data are never rendered. Unknown causes remain classified as
unknown. Shared preparation failures are reported at runtime level; only failures
attributed by the planner are logged against a strategy.

## Execution

One discovery cycle groups executor metadata, account roots, event evidence and
canonical checks. Providers can fill authorized inputs or masked calldata only.
Independent getters use bounded JSON-RPC batches and explicitly safe Multicall3
reads; numerical dependencies use caller-correct RPC-only lenses. Stateful recipe
effects always execute in order.

The planner packs same-executor multicalls and, when the caller already supports
it, delegated cross-executor atomic batches. AccessManager callers batch ready
executors through the manager's own multicall. It verifies numerical witnesses,
permissions and the exact final unchanged-code transaction. Oversized execution
lists are packed into a verified prefix; remaining work stays eligible for later
cycles. Native repetition uses bounded growth probes rather than scanning every
prefix length. Send mode can submit separate envelopes for independent accounts
with consecutive nonces and tracks each envelope's receipt independently.

Planning and signing share `txManager.maxGas` (default 16,777,216), bounded also
by the fresh block gas limit. Set an explicit YAML budget for other chain limits.
The sender estimates gas, applies bounded EIP-1559 fees and checks a fresh
sending-endpoint balance against the final maximum gas cost before signing.
The read RPC must serve `eth_getBalance`; invalid, unavailable or
insufficient funding leaves no signed transaction or active nonce ownership.
Send mode checks for access-list gas savings. On Ethereum mainnet, it sends
next-block bundles through the SDK's built-in builder network. A fresh standalone
send without a business deadline or fixed target also gets one attempt through
Flashbots Protect Fast and MEV Blocker Fast. Flashbots is capped at two eligible
blocks. MEV Blocker Fast has no block cap field. Set `chain.bundleRelayUrls` to
use an explicit route list. `chain.bundleAuthKeyEnv` can supply a persistent
authentication identity separate from the transaction signer.
Each solver process configures its own signer. Both services reuse the SDK
transaction lifecycle for nonce admission, fees, signing and receipts. Solver
orchestration and providers select existing orders or claims. Signed recipe work stays owned in RAM until canonical confirmation.
Ambiguous sends retain their identity; exact rebroadcasts and bounded fee
replacements use the same nonce. Shutdown drains admitted work before RPC closes.
An unknown consumed nonce retains ownership until its exact receipt is found. After a
canonical successful receipt, native work finishes and optional external tasks
continue with their original order identity. External tasks reserve their account.
After a confirmed revert, each selected executor waits at least its configured
interval. The retry delay starts at that interval or one minute, whichever is
longer, and doubles on consecutive reverts up to one hour. Intervals longer
than an hour stay in effect.

Built-in integrations cover CoW orders, Liquid Lane consumer RFQ, Merkl proofs
and standalone claims, native issuer and 3F standalone claims, Iris settled proceeds
claims on Ethereum, and isolated Aave capacity probing. Other native operations
execute through committed recipes. Liquid Lane connector acquisition and calldata
construction belong to vault-solver.
See [provider contracts and supported shapes](docs/PROVIDERS.md).

## Development

```sh
make check       # both modules: build, race tests, vet, lint, lens artifact checks
make integration # ephemeral loopback Anvil; no external chain or live credentials
make generate    # pinned abigen v2 bindings, wire types and RPC-only lenses
```

This checkout's daemon builds against its local `sdk/` through a module replace,
including container builds. External hosts can pin a repository commit as a Go
pseudo-version using the [SDK installation commands](docs/MERKLE-SDK.md#install-in-an-external-host). Runtime
APIs changed with this RAM rewrite; migrate callers rather than using old journal
interfaces. Remove `stateDir` from existing YAML; strict decoding rejects the
removed field. Existing state files are ignored and are not deleted automatically.

See [architecture](docs/DESIGN.md), [transactions](docs/TRANSACTIONS.md),
[SDK host ownership](docs/MERKLE-SDK.md), and [verification scope](docs/VERIFICATION.md).
