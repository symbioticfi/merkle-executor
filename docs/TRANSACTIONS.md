# Transaction lifecycle in RAM

The executor and vault-solver's Merkle integrations use `sdk/transaction.Manager`.
Native vault-solver integrations retain their existing engine and behavior.
Each Merkle process supplies its signer,
RPC backend, YAML configuration and logger, then explicitly calls `Initialize`
and runs `Start`. Each solver process is configured with its own signer; this is
trusted deployment configuration, not a runtime restriction. Constructors start
no workers. All transaction state stays in RAM.

Solvers and providers discover and prioritize orders or claims. The manager
receives the chosen destination and calldata through `Send` or `SendAsync`.
Requests may carry a business deadline, a stricter fee ceiling and an
obsolescence check. Results contain signed hashes, an error and, only after
canonical confirmation, a receipt. `Included`, `Reverted` and `Uncertain` derive
facts from that evidence; an error alone never proves a signed call did not land.

Recipe keepers use `manager.Sender(name)`, a `Submit`/`Poll`/`Busy` view of the
same worker. The keeper retains its immutable plan while the sender ticket is
busy. A canonical receipt authorizes settlement; a canonical revert halts the
selected recipe members. If an older owned call wins the same nonce, the newer
plan is discarded without settlement and must be freshly prepared.

## Deadline-aware batches

`SendPrepared` reserves the signer's lane before asking a host to build a
request. The callback returns the submission cutoff for the initial signature
and broadcast. The request deadline governs confirmation and subsequent signing.

Run `transaction.BatchQueue` on the host lifecycle context to queue deadline-bound
work and combine compatible items. After lane admission, the queue opens a batch
window and calls the host's `Prepare` and `Build` callbacks. The host chooses the
window and validates the work. The queue defers incompatible items and retries
work that missed its cutoffs before signing while its callers are still waiting.
Members sharing a transaction receive the same outcome. The optional
`Release` callback unwinds excluded, unsigned or canonically reverted work.
Included or uncertain work stays with the host's reconciliation policy.
Use `recipes.BatchRoutedExecutions` to compose and simulate already authorized
calls sharing a direct executor or AccessManager route.

For independent work, a window can enable `SeparateTransactions`. The queue
still tries to extend compatible multicalls, then builds a separate transaction
for each remaining group. Hosts with already built calls can use
`SendPreparedGroup` directly. The group shares a submission cutoff and each
transaction has its own confirmation deadline and result. The worker checks
the aggregate maximum sender cost and registers each consecutive nonce before
broadcasting in order, without waiting for an earlier receipt. A revert affects
only its own transaction.

Settlement hosts use `Sender.SubmitGroup` when each envelope needs a strict
receipt ticket. Tickets retain signed ownership after the business deadline,
and each receipt is routed to its own execution or award. The keeper keeps
its validated multicalls and groups separate envelopes only across independent
accounts. The shared sender probes for access-list savings and targets the next
block on any configured bundle relays.

## Signing and fees

Before each signature, the manager checks the business deadline, optional
obsolescence callback, current nonce, gas estimate and sending-endpoint balance.
Funding must cover the final maximum gas cost. The signer must preserve the
exact unsigned payload and configured identity. Every signed original and
replacement is recorded before broadcast, including ambiguous and rejected
responses. Failures after signing never erase that identity.

`Config.MaxGas` defaults to 16,777,216 and is also bounded by the fresh block gas
limit. Hosts give the same budget to planning and signing. Fees use recent market
tips and a cap of twice the base fee plus tip, bounded by `MaxFeeGwei` and any
stricter request cap. `MaxFeePerGas` exposes the default pricing for solver economics.
A request can set `FeeHistoryPolicy` to select a lookback window and reward
percentile. The policy takes the lower median of the per-block rewards, with a
1 wei minimum and the configured maximum initial tip. It uses the history's
next-block base fee when calculating the initial fee cap.
`Request.OptimizeAccessList` enables the bounded probe alongside plain gas
estimation. The SDK chain client compares return data, logs and gas use at the
same canonical head before choosing the access list. Hosts with their own
backend can delegate to `chain.OptimizeAccessList`.

`transaction.NewBundleRouter` supplies the Ethereum mainnet builder catalog.
It covers the core-synchronizer routes, direct Beaver Build and
[Flashbots multiplexing](https://docs.flashbots.net/flashbots-auction/advanced/multiplexing)
across the registered builders. Multiple ingresses are available for BuilderNet,
Titan, Bombora, Eureka and Ultra Sound. The router warms connections, ranks
regions using recent round-trip times, hedges slow requests and retries transient
failures before the cutoff. Every delivery uses the same signed bytes. A separate
request identity authenticates the bundle and can be generated in memory.

With a router configured, the manager targets the next block automatically for
single transactions and ordered groups through the builders. Eligible work with
an automatic target is resubmitted as the head advances, with consecutive
nonces kept together. An explicit target expires at its chosen block and time. A relay acknowledgment never settles the transaction.
Canonical receipts settle each signed transaction independently.

The built-in mainnet routes also submit fresh standalone sends without a
business deadline or fixed target to Flashbots Protect Fast and MEV Blocker
Fast. Flashbots receives the second eligible block as its maximum. MEV Blocker
Fast has no advertised expiration field, so the SDK makes one submission and
keeps tracking it until canonical settlement. Later attempts use block-targeted
bundles. An explicitly configured relay list is the entire route set.

`BundleRouter.StagePreview` restricts early delivery to an exact Ethereum slot
on builders that support ordered replacements. A preview handle can withdraw
or finalize that submission with the same nonces and an increasing replacement
sequence. Debuilder also supports an opt-in height range under the exact slot's
timestamp. Callers retain nonce ownership through canonical settlement.

A request can set `ConfirmAtInclusion` when its deadline requires replying in
the block that mined it. The manager rechecks the canonical inclusion block
and receipt using depth zero. Other requests use the configured descendant
depth. Identical signed transactions use their first owner's policy.
Replacements use `ReplacementInterval` as their normal cadence and wait for
chain-head progress. Both fee fields increase by at least 12.5% over accepted
fees, with fresh gas and funding checks. Rejected candidates do not raise the
accepted fee floor. Exact rebroadcasts preserve signed bytes. Successful submissions
are replayed at the replacement cadence; ambiguous or failed responses use a
five-second retry interval, capped by the replacement interval and checked at each poll.

## Ownership and receipts

One worker owns the signer's unresolved nonces and their signed variants.
Ordinary admission works on the lowest unresolved nonce. A same-block group
can open consecutive nonces on an idle signer. On a deadline, the SDK returns
uncertain results for the signed transactions whose receipts are unresolved
and retains ownership for subsequent reconciliation. A later request may
replace the lowest unresolved nonce with the normal fee and funding checks.
The caller's
operation deadline bounds the first signature; the request's business deadline
bounds later signing. Request expiry or obsolescence returns an uncertain result
while retaining signed attempts. A freshly validated direct request can replace
that nonce. A keeper ticket instead stays busy and observes its signed work
through expiry, without further signing.

Receipt polling rotates through retained hashes, interleaving recent attempts.
A failed lookup does not prevent checking the remaining hashes. Receipt sweeps
have a separate deadline from the mined-nonce check and any relay attempt.
Receipt evidence
must match the owned hash,
canonical inclusion block, ancestry and configured confirmation depth, including
for reverts. Missing or reorganized receipts and foreign nonce advancement do
not prove execution. A winning older attempt is never credited to a newer
request. The manager retains at most 256 signed variants at one unresolved nonce
and stops signing at that bound rather than evicting identities.

`PollInterval` defaults to two seconds, `ReplacementInterval` to 30 seconds and
`ShutdownTimeout` to one minute. Shutdown stops admission and drains signed work
within that bound before the host closes RPC dependencies. Hosts own metric
registration and tracing. Optional SDK counters record request
outcomes, broadcasts and canonical gas/fees, with gauges for in-flight work and
unresolved nonce ownership. Canonical costs are recorded even when the original
caller has returned. There are no observer callbacks or background telemetry
workers. A late inclusion may still have no integration-specific fill metric.

Restart loses hashes, order identities and reservations while external work may
continue. Settle external work before restarting or upgrading. There is no
serialization or restart recovery.

The transaction history has three distinct stages: the original `sdk/txengine`
used congestion-aware pricing and automatic replacements; the RAM rewrite at
`8629423` used exact rebroadcasts; the current manager supports automatic bounded
replacements again. Its replacement policy is deliberately simpler than the
original block-congestion policy.

Metrics are opt-in: the host calls `transaction.NewMetrics` with its Prometheus
registerer, assigns `Manager.Metrics` before starting the worker, and owns the HTTP
endpoint. This daemon prefixes the six neutral transaction metric families with
`merkle_executor_`; vault-solver's Merkle hosts use `solver_bot_merkle_`. Request
counters count admitted work; broadcast acceptance is not evidence of inclusion.
