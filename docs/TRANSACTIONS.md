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

`SendPreparedGroup` reserves the signer's lane before calling the host to
build requests. The group shares an initial submission cutoff. Each request
has its own confirmation deadline and outcome.

`BatchQueue` runs on the host lifecycle context. It tries compatible multicalls
first, then uses consecutive nonces for independently prepared work that needs
separate transactions. The host chooses the window and supplies `Prepare`,
`Build` and optional `Release` callbacks. `Release` unwinds excluded, unsigned
or reverted work. Members of one multicall share its result.
`recipes.BatchRoutedExecutions` composes and simulates calls on a shared route.

`Sender.SubmitGroup` gives settlement hosts one receipt ticket per execution
or award. The keeper groups separately simulated envelopes across disjoint
accounts. The worker checks the combined funding and records every signed nonce
before broadcast.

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

`NewBundleRouter` defaults to the Ethereum mainnet builder catalog, including
[Flashbots multiplexing](https://docs.flashbots.net/flashbots-auction/advanced/multiplexing).
It warms and ranks regional endpoints and retries transient errors within the
cutoff. The manager resubmits eligible bundles as the head advances. Explicit
targets expire at their chosen block and time.

Fresh standalone requests without a business deadline or fixed target also
get one attempt through Flashbots Protect Fast and MEV Blocker Fast.
Flashbots gets a two-block cap. MEV Blocker Fast exposes no block cap.
An explicit relay list replaces the default routes.

`BundleRouter.StagePreview` sends exact-slot previews to builders supporting
sequenced replacement. Callers can finalize or withdraw a preview and retain
nonce ownership through canonical settlement.

`ConfirmAtInclusion` rechecks the canonical receipt with depth zero.
Identical signed transactions use their first owner's confirmation policy.
Replacements use `ReplacementInterval` as their normal cadence and wait for
chain-head progress. Both fee fields increase by at least 12.5% over accepted
fees, with fresh gas and funding checks. Rejected candidates do not raise the
accepted fee floor. Exact rebroadcasts preserve signed bytes. Successful submissions
are replayed at the replacement cadence; ambiguous or failed responses use a
five-second retry interval, capped by the replacement interval and checked at each poll.

## Ownership and receipts

One worker owns the signer's unresolved nonces and their signed variants.
Ordinary admission works on the lowest unresolved nonce. A same-block group
can open consecutive nonces on an idle signer. The caller's operation deadline bounds the first signature; the request's business deadline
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
